// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/protoconv"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// convertedCaller 是协议转换路径的 UpstreamCaller：请求体已由
// handleFormat 按方向转换（route.body，含 stream/model 字段），本实现按模板
// 协议调用上游（与 responsesCaller/anthropicCaller 同构），响应反向转换回
// 客户端协议：
//   - 流式：每帧经 protoconv.StreamMapper 映射后写出（sserelay Mapper；
//     用量按原始帧采样，Messages 与回执共用同一组计数）
//   - 非流式：上游响应 JSON 整体 ConvertResponse 转换
//
// 日志按客户端协议记录（buildLog format 参数 = 客户端格式——客户端视角的
// 请求格式）；用量提取仍按模板协议（上游字节不变）。
type convertedCaller struct {
	p   *Proxy
	dir domain.ProtocolConvert
}

// convertedStreamMapper 普通转换与 Codex 转换共用的客户端编码层。Gemini 映射产物
// 是裸 JSON 对象，其余方向已经是 SSE。逐帧与 EOF 补帧都先回填模型再编码。
type convertedStreamMapper struct {
	*protoconv.StreamMapper
	client      domain.RequestFormat
	clientModel string
	gw          geminiFrameWriter
}

func (m *convertedStreamMapper) geminiWriter() *geminiFrameWriter {
	if m.client == domain.FormatGemini {
		return &m.gw
	}
	return nil
}

func (m *convertedStreamMapper) mapEvent(ev sserelay.Event) ([]byte, bool) {
	return m.encodeMapped(m.Map(string(ev.Event), ev.Data))
}

func (m *convertedStreamMapper) encodeMapped(frame []byte, drop bool) ([]byte, bool) {
	if drop || len(frame) == 0 {
		return nil, true
	}
	// Gemini's array delimiter belongs in the same write as the terminal object.
	return m.encode(frame, m.Done()), false
}

// Done can also mean a dropped failure. Only the transition that actually
// produced target bytes may ask the relay for a flush receipt.
func mappedTerminal(m *protoconv.StreamMapper, wasDone bool, frame []byte, drop bool) bool {
	return !wasDone && m.Done() && !drop && len(frame) != 0
}

// An explicit reader cancellation must reach classifyStreamExit even when
// the request is still live. A reader-only deadline can settle after a flush.
func canSettleConvertedTail(through bool, err error) bool {
	return through && (err == nil || !errors.Is(err, context.Canceled))
}

func (m *convertedStreamMapper) finish() []byte {
	// FinishOnce 是唯一终态门；数组已闭合时 close 也不再产出。
	return m.encode(m.FinishOnce(), true)
}

func (m *convertedStreamMapper) encode(frame []byte, terminal bool) []byte {
	gw := m.geminiWriter()
	if gw == nil {
		return rewriteConvertedFrames(frame, m.clientModel)
	}
	frame = rewriteResponseModelJSON(frame, m.clientModel)
	if terminal {
		return gw.close(frame)
	}
	return gw.frame(frame)
}

func writeConvertedStreamError(out *sserelay.Output, gw *geminiFrameWriter, client domain.RequestFormat, err error, f streamFailure, terminalSeen bool, key string) {
	if gw != nil {
		geminiWriteStreamError(out, gw, streamErrMessage(err), geminiErrorStatus(f))
		return
	}
	clientStreamError{message: streamErrorText(err, client, key)}.writeFrame(out, client, terminalSeen)
}

// convertedStreamUsage 把 relay 采样的分量留在同一处，避免闭包逐项捕获计数。
// 只有 Messages 需要合并写入明细，并在构造回执时冻结计数。
type convertedStreamUsage struct {
	it, ot, cr, cc, cc1h int64
	cache                anthropicCacheState
	tools                domain.ToolCallCounts
	sealed, generated    bool
	sourceTerminal       domain.StreamTerminal // independent of usage sealing and mapper.Done()
}

func (u *convertedStreamUsage) observeMessages(name string, data []byte) {
	if u.sealed {
		return
	}
	var f anthropicUsageFrame
	var ok bool
	switch name {
	case "message_start":
		if f, ok = scanAnthropicUsageFrame(data, true); !ok {
			return
		}
		u.it, u.cr = f.it, f.cr
	case "message_delta":
		u.ot = 0 // 缺 usage 的 delta 仍重置输出。
		if f, ok = scanAnthropicUsageFrame(data, false); !ok {
			return
		}
		u.it, u.cr = f.completeInput(u.it, u.cr)
		u.ot = f.ot
	default:
		return
	}
	f.mergeCacheState(&u.cache)
	f.mergeToolUse(&u.tools)
}

// 有效 stop/error 在构造帧前调用；缺帧则在 EOF 补帧前或失败出口调用。
// 这里只管用量，终态幂等仍归 FinishOnce。
func (u *convertedStreamUsage) sealMessages(m *protoconv.StreamMapper) {
	if !u.sealed {
		u.cc, u.cc1h = u.cache.finalize()
		m.ApplyMessagesUsage(u.it, u.ot, u.cr, u.cc)
		u.sealed = true
	}
}

// streamSupported 流式能力查询的间接层（测试可替换）：未接线的方向必须在这里
// fail-closed 成 400，而不是放行后给客户端一个 200 + 空流。
var streamSupported = protoconv.StreamSupported

func (c *convertedCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	p := c.p
	client, target := clientAndTargetOf(c.dir)
	// 车道可观测（spec gemini-native-passthrough §5.2 / §14-E3）：gemini 客户端面
	// 走的是**转换**车道（组里没有可用 gemini 模板，原生直通选号失败后才兜底到
	// 这里），与 caller_gemini.go 的 `gemini_lane=native` 成对。字段值由
	// `geminiLane` 唯一格式化；只对 gemini 客户端记，其余 9 个方向的日志面零变化。
	// **只加 gemini_lane**（§7 授权集的唯一新增字段）：方向名不进日志——它与
	// gemini_action/gemini_lane 的值域不交叉，多写一个字段等于绕过 spec 的日志面
	// 裁决（A-M4）。热路径纪律：`DebugEnabled()` 先判，info 档下零字段构造。
	if client == domain.FormatGemini && p.log.DebugEnabled() {
		p.log.Debug("gemini converted call",
			logx.String("gemini_lane", geminiLane(false)),
			logx.String("gemini_action", geminiAction(stream)))
	}
	opTag := convertedOpTag(c.dir)
	// 转换路径按目标上游协议记录用量和质量，响应再反向转换回客户端协议。
	// codex 凭证分流：目标协议 = openai-responses 且账号为 codex 类型 → 上游走
	// codex SDK 适配层（不再经通用 aiclient——codex 模板 BaseURL=="" 走 aiclient
	// 会得空 scheme → `unsupported protocol scheme ""`）。分流在 aiclient 分支前。
	if target == domain.FormatOpenAIResponses && credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
		return p.callConvertedCodexResponses(ctx, w, r, reqID, groupID, start, sel, body, stream, c.dir)
	}

	if stream {
		// 流式 fail-closed 守卫：**必须在写 SSE 头之前**。未接线的流式
		// 方向若放行，客户端会拿到 200 + 空流（StreamMapper.Map 对未注册
		// 方向静默丢帧），比 400 难排查得多。
		if !streamSupported(c.dir) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "streaming is not supported for this protocol conversion"}})
			sel.HandleOrDetached().Release()
			return http.StatusBadRequest, nil, true, nil
		}
		reqModel := gjson.GetBytes(body, "model").String()
		ctx, cancel := p.streamBudgetCtx(ctx)
		write := dispatchWrite{cancel: cancel}
		defer write.releaseLocal(ctx)
		// gemini 的 stream 在 URL 而不在 body ⇒ 必须把 `"stream":true` 显式写进
		// 上游体；对既有两方向字节等价（`setStreamAndModel` 在"已是 true 且 model
		// 相同"时短路返回原切片，A13 用字节对比钉住）。
		streamBody, err := setStreamAndModel(body, true, sel.Model)
		if err != nil {
			return 0, nil, false, err
		}
		var resp *http.Response
		// request_patch：作用于**转换后的上游 body**，键 = 目标格式（spec §3 矩阵）；
		// 既有变换（setModel）之后、出网之前最后一步。
		switch target {
		case domain.FormatOpenAIResponses:
			streamBody = p.bodyPatch(sel, patchKeyResponses, streamBody)
			resp, err = p.clients.ResponseRaw(ctx, sel.TemplateID, sel.BaseURL, targetPath(sel, pathKeyResponses, defaultPathResponses), cred, streamBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKeyResponses, cred))
		case domain.FormatAnthropic:
			streamBody = p.bodyPatch(sel, patchKeyAnthropic, streamBody)
			resp, err = p.clients.AnthMessageRaw(ctx, sel.TemplateID, sel.BaseURL, targetPath(sel, pathKeyAnthropic, defaultPathAnthropic), cred, streamBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKeyAnthropic, cred))
		case domain.FormatOpenAIChat:
			streamBody = p.bodyPatch(sel, patchKeyChat, streamBody)
			resp, err = p.clients.ChatCompletionRaw(ctx, sel.TemplateID, sel.BaseURL, targetPath(sel, pathKeyChat, defaultPathChat), cred, streamBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKeyChat, cred))
		case domain.FormatGemini:
			// gemini 原生上游（spec chat-to-gemini §4.3）：路径由单一展开器生成
			// （`v1beta/models/{model}:streamGenerateContent`，流式追加 `alt=sse`），
			// 凭据只走 `x-goog-api-key`（**不用** `?key=`）；转换体里的 model/stream
			// 在 bodyPatch 之后、出网之前剥离（模型在 URL、流式在 URL 动作）。
			streamBody = stripGeminiEnvelope(p.bodyPatch(sel, patchKeyGemini, streamBody))
			resp, err = p.clients.RawPost(ctx, sel.TemplateID, sel.BaseURL, geminiUpstreamPath(sel.CredentialType, sel.Upstream, sel.Model, true), "x-goog-api-key", cred, streamBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKeyGemini, cred))
		}
		if err != nil {
			return statusOf(err), upstreamBody(err), false, err
		}
		upstream := streamBodyOwner{resp.Body}
		defer upstream.close()
		if resp.StatusCode != http.StatusOK {
			// 2xx-非-200 归一 502 再交 pipeline（attempt_outcome 拒绝 ResultFailed+2xx）。
			return streamUpstreamStatus(resp.StatusCode), readUpstreamBody(resp), false, nil
		}
		mapper := convertedStreamMapper{StreamMapper: protoconv.NewStreamMapper(c.dir), client: client, clientModel: sel.ClientResponseModel(reqModel)}
		gw := mapper.geminiWriter()
		out := newClientStreamOutput(w, r, gw, p.cfg.StreamKeepaliveInterval, sserelay.OutputOptions{Ctx: ctx, Cancel: cancel})
		write.out = out
		var sampled convertedStreamUsage
		switch target {
		case domain.FormatAnthropic, domain.FormatOpenAIResponses, domain.FormatOpenAIChat:
			sampled.sourceTerminal = domain.StreamTerminalUnseen
		}
		// gemini 上游的累计用量状态（逐字段覆盖；其它目标不用它）。
		var gusage geminiUsageFields
		// Responses 目标走 respStreamCounts（done 累加 / completed 取代，imgOn 门与原生车道同源）。
		counts := respStreamCounts{imgOn: respImageDetectOn(sel)}
		// TTFT 与用量均看写出前的上游原始帧。
		var ttft *int64
		// 异步续接（仅 resp→mess 方向）：首个可续接映射结果 id 出现时快照入队
		// 一次。id 由 mapper 显式返回（BindableID），不从映射帧机械解析。
		var contEnqueued bool
		fromMessages := target == domain.FormatAnthropic
		result := sserelay.RelayWithResult(ctx, w, resp.Body, sserelay.Config{
			Output: out,
			Terminal: func() []byte {
				if fromMessages {
					sampled.sealMessages(mapper.StreamMapper)
				}
				return mapper.finish()
			},
			ProcessFrame: func(ev sserelay.Event, _ sserelay.FrameState) ([]byte, sserelay.FrameAction, error) {
				// 映射器自产的 response.failed 是正常返回的帧，不经过 relay 错误出口。
				project := func(text string) string { return responsePublicField(text, upstreamKeyOf(sel)) }
				wasDone := mapper.Done()
				var mapped []byte
				var drop bool
				if fromMessages {
					// 映射与原帧采样共用一次事件名推断，不跨回调保留帧字节。
					name := string(ev.EventName())
					if name == "message_stop" && endsWithBlankLine(ev.Raw) {
						sampled.sourceTerminal = domain.StreamTerminalSeen
					}
					seal := func() { sampled.sealMessages(mapper.StreamMapper) }
					mapped, drop = mapper.encodeMapped(mapper.MapMessages(name, ev.Data, seal, project))
					sampled.observeMessages(name, ev.Data)
				} else if wasDone && target == domain.FormatOpenAIResponses && client != domain.FormatGemini && isSourceSSEDone(ev) {
					// Chat/Messages 已产出终态；Gemini 自行统计尾帧丢弃。
					drop = true
				} else {
					mapped, drop = mapper.encodeMapped(mapper.MapWithResponseErrorText(string(ev.Event), ev.Data, project))
				}
				// 仅 Responses 的协议帧不计时，仍按源帧采样（含 mapper drop）。
				var info responsesFrameInfo
				if target == domain.FormatOpenAIResponses {
					info = classifyResponsesFrame(ev)
					if info.Terminal {
						sampled.sourceTerminal = domain.StreamTerminalSeen
						sampled.generated = sampled.generated || info.usageTerminal()
					}
				}
				if ttft == nil && !info.Protocol {
					ms := time.Since(start).Milliseconds()
					ttft = &ms
				}
				// Messages 已在上方复用事件名采样；其余协议同样只读原始帧。
				switch target {
				case domain.FormatOpenAIResponses:
					// 宿主工具/图片计数和 usage 复用 TTFT 的源帧分类。
					counts.onFrame(info.Kind, ev.Data)
					// 终态两态都取用量：`response.incomplete`（流式截断）带的
					// usage 是这一轮**唯一**的用量，漏掉就等于计 0（spec
					// gemini-to-resp §6.3；判据已归一为 `usageTerminal()`，
					// spec backlog-behavior-fixes S2：completed|incomplete，
					// **不含 failed**——失败轮的 usage 不入账）。
					if info.usageTerminal() {
						if t, ok := responsesCompletedUsage(ev.Data); ok {
							sampled.it, sampled.ot, sampled.cr, sampled.cc = t.it, t.ot, t.cr, t.cc
						}
					}
				case domain.FormatOpenAIChat:
					if isSourceSSEDone(ev) && endsWithBlankLine(ev.Raw) {
						sampled.sourceTerminal = domain.StreamTerminalSeen
					}
					// chat 用量只在末帧（choices:[] + usage 对象）出现；中间帧的
					// usage 键存在但值为 null —— chatStreamUsage 已内建存在判定。
					if t, ok := chatStreamUsage(ev.Data); ok {
						sampled.it, sampled.ot, sampled.cr, sampled.cc = t.it, t.ot, t.cr, t.cc
					}
				case domain.FormatGemini:
					// gemini 的 usageMetadata 是**累计值**：**逐字段**存在才覆盖、
					// 缺失保持（spec §4.6）。用一个"对象存在"开关是错的：末帧只回
					// promptTokenCount 会把已见到的输出清零（少收），缺
					// cachedContentTokenCount 会把净额还原成 gross（多收）。
					gusage.merge(geminiUsage(ev.Data))
				}
				// 续接入队（W4）：Codex 凭据在上方已分流到 callConvertedCodexResponses，
				// 此处只有 API key 账号；Codex 不绑定续接。
				if !drop && !contEnqueued && p.contBindWired() && c.dir == domain.ProtocolConvertRespToMess {
					if id := mapper.BindableID(); id != "" {
						p.contEnqueue(ctx, contProtocolREST, id, groupID)
						contEnqueued = true
					}
				}
				if mappedTerminal(mapper.StreamMapper, wasDone, mapped, drop) {
					return mapped, sserelay.WriteThrough, nil
				}
				if drop {
					return nil, sserelay.Drop, nil
				}
				return mapped, sserelay.Write, nil
			},
		})
		err = result.Err
		source := sampleStreamSource(result, sampled.sourceTerminal, nil)
		var facts responseExitFacts
		var borrowedFatal bool
		if err != nil {
			facts = directResponseExit(out, result, nil)
			if sampled.generated {
				facts.stopBeforeClose(ctx, r.Context(), time.Time{}, true)
			}
			if target == domain.FormatOpenAIResponses && result.ReadErr != nil && !result.ReadMasked && !facts.state.WriteFailed && !result.Through {
				err, borrowedFatal = (responseDelivery{}).externalReadCause(facts)
			}
		}
		if err == nil || result.Through || facts.denied {
			out.Finish()
		}
		upstream.close()
		// A clean Responses tail can first lose ingress during Close. The
		// sealed Output is still leased; snapshot only that new failure.
		if err == nil && target == domain.FormatOpenAIResponses && result.Through && r.Context().Err() != nil {
			facts = directResponseExit(out, result, nil)
		}
		if canSettleConvertedTail(facts.through, err) {
			facts.otherSource = target != domain.FormatOpenAIResponses
			facts.finishRead(ctx, r.Context())
			err = facts.err
		}
		if target == domain.FormatGemini {
			sampled.it, sampled.ot, sampled.cr = gusage.tuple()
		} else if fromMessages {
			sampled.sealMessages(mapper.StreamMapper) // 失败/中止可能未经过终态或 EOF。
		}
		it, ot, cr, cc, cc1h := sampled.it, sampled.ot, sampled.cr, sampled.cc, sampled.cc1h
		img := counts.imageCount()
		tools := counts.toolCounts()
		// total 不在此处算（spec 2026-12-07-stats-cache-accounting §2）：usageTuple
		// 不带 total 字段，唯一计算点在 buildLog（(it + ii) + cr + cc + (ot + io)，
		// 即 gross 输入 + 输出）。本车道的 it/cr/cc/ot 分量原样交给它合成——
		// 成功/失败出口共用下面同一个元组。
		// 缓存写 TTL 明细只在 Anthropic target 有信号（spec R1.9 形式）：非 Anthropic
		// target 显式写 cc1h: 0，Anthropic target 写 finalize 后的变量——两分支各自
		// 构造，不用一个共享字面量 `cc1h: cc1h`（否则未来重构失去「显式 0」保护）。
		var u usageTuple
		if fromMessages {
			tools = sampled.tools
			u = usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: cc1h, calls: img, tools: tools}
		} else {
			u = usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: 0, calls: img, tools: tools}
		}
		usage := AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}
		timing := AttemptTiming{LatencyMS: time.Since(start).Milliseconds(), TTFTMS: ttft}
		if err != nil {
			state := facts.state
			if facts.denied {
				base := convertedOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultFailed, 502, CommitUpstreamResponded, false, true, false)
				return p.finishDeliveryStop(ctx, w, r.Context(), groupID, start, sel, client, base, u, facts, false, source.freeze(r.Context(), ctx, state))
			}
			// 统一出口判定（§3.7）：取消/写失败不补写；未提交交 pipeline；已提交写 SSE error。
			exit := classifyStreamExit(ctx, out, err, usage, ttft)
			if exit == streamExitUncommitted {
				if d := dispatchFromContext(ctx); d != nil {
					d.carryStreamObservation(source.freeze(r.Context(), ctx, state))
				}
				// Conversion owns its writer; both vetoes travel on the outer
				// call failure, never on a direct stream receipt.
				code := upstreamStatusOf(err)
				err = markGatewayBudget(ctx, err)
				if target == domain.FormatOpenAIResponses && (state.FrameRefused || borrowedFatal) {
					err = withRetryAdvice(err, sdkbridge.RetryAdvice{Forbidden: true})
				}
				return code, nil, false, err
			}
			// 已提交 / 写失败：唯一归因（§3 序 0a–0c + 1–5）。
			f := streamFailureOf(ctx, exit, err, upstreamKeyOf(sel))
			framesSent, writeFailed := state.Delivery == sserelay.DeliveryBusiness, state.WriteFailed
			observation := source.freeze(r.Context(), ctx, state)
			if exit != streamExitClientCancel && state.Delivery != sserelay.DeliveryNone {
				publicErr := err
				if client == domain.FormatOpenAIResponses && result.ReadErr != nil {
					// A raw reader cannot certify a provider payload. Keep its
					// status and diagnostics, not a potentially borrowed RawJSON.
					publicErr = nil
				}
				writeConvertedStreamError(out, gw, client, publicErr, f, result.Through, upstreamKeyOf(sel))
			}
			// 客户端取消与上游中断区分：取消不计健康惩罚，两者都仍需计费落账。
			var outcome AttemptOutcome
			if exit == streamExitClientCancel {
				outcome = mergeDispatchBase(ctx, convertedOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultClientCancel, 0, CommitResponseStarted, true, true, false))
			} else {
				code := statusOf(err)
				commit := CommitUpstreamResponded
				business := false
				if code == 0 {
					commit = CommitSentAmbiguous
					business = true
				}
				outcome = mergeDispatchBase(ctx, convertedOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultFailed, AttemptStatus(code), commit, business, true, false))
			}
			p.observeDispatchOutcome(ctx, outcome, timeoutHealth(f, framesSent))
			l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, logStatusForFailure(f), f.ET, u, start))
			l.TTFTMS = ttft
			l.ErrorMessage = f.message()
			l.Stream = observation
			// 交付事实（唯一折算入口）：framesSent/writeFailed 取补写前快照，
			// clientCancel 由出口归因派生（0a/0c）。
			p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
			return 0, nil, true, nil
		}
		usage = AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}
		timing = AttemptTiming{LatencyMS: time.Since(start).Milliseconds(), TTFTMS: ttft}
		outcome := mergeDispatchBase(ctx, convertedOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultSuccess, 200, CommitResponseStarted, true, true, false))
		health := &AttemptHealthEvent{Kind: rule.KindOK}
		p.observeDispatchOutcome(ctx, outcome, health)
		// 成功出口复用同一元组（total 由 buildLog 按分量合成，见上）。
		l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, 200, domain.ErrNone, u, start))
		l.TTFTMS = ttft
		p.finish(ctx, start, sel, withCommit(l, CommitResponseStarted))
		return 200, nil, true, nil
	}

	reqModel := gjson.GetBytes(body, "model").String()
	var data []byte
	var it, ot, cr, cc, cc1h int64
	// 注：这里校验的是**转换后**的请求体（caller.go 先 ConvertRequest 再派发）。
	// 客户端原始体里的重复 model 键由转换器按 last-wins 收敛成单键，随后必然经过
	// setModel 改写成路由选定的 sel.Model（两者不同则改写，相同则本就一致），因此
	// 不存在「路由看首个、上游执行末个」的分叉；原生格式则在校验里直接拒掉重复键。
	if err := validateNonStreamBody(body, false); err != nil {
		// 客户端协议感知的错误信封（gemini → google 信封；其余与 BASE 逐字节
		// 相同）——spec gemini-to-resp §5.6 的 T1 遗留①。
		writeMessageOnlyError(w, client, http.StatusBadRequest, "invalid request body: "+err.Error())
		sel.HandleOrDetached().Release()
		return 400, nil, true, nil
	}
	upBody, setErr := setModel(body, sel.Model)
	if setErr != nil {
		writeMessageOnlyError(w, client, http.StatusBadRequest, "invalid request body: "+setErr.Error())
		sel.HandleOrDetached().Release()
		return 400, nil, true, nil
	}
	var path, authHeader, auth string
	// patchKey = **目标格式**键（转换车道作用于转换后的上游 body，spec §3）；
	// decorator 的 {api_key} 来源是原始 cred（不能拿 auth 反解：anthropic 分支
	// auth 是裸 cred、openai 分支是 "Bearer "+cred，两者形态不同）。
	var patchKey domain.UpstreamPathKey
	switch target {
	case domain.FormatOpenAIResponses:
		path, authHeader, auth = targetPath(sel, pathKeyResponses, defaultPathResponses), "Authorization", "Bearer "+cred
		patchKey = patchKeyResponses
	case domain.FormatAnthropic:
		path, authHeader, auth = targetPath(sel, pathKeyAnthropic, defaultPathAnthropic), "x-api-key", cred
		patchKey = patchKeyAnthropic
	case domain.FormatOpenAIChat:
		path, authHeader, auth = targetPath(sel, pathKeyChat, defaultPathChat), "Authorization", "Bearer "+cred
		patchKey = patchKeyChat
	case domain.FormatGemini:
		// gemini 原生上游（非流式 `:generateContent`）：路径走同一展开器（stream=false），
		// 鉴权头 `x-goog-api-key`（原值，无 Bearer 前缀）。
		path, authHeader, auth = geminiUpstreamPath(sel.CredentialType, sel.Upstream, sel.Model, false), "x-goog-api-key", cred
		patchKey = patchKeyGemini
	default:
		// 未接线的目标协议：显式拒绕（不得带空 path 去拼 URL）。
		writeMessageOnlyError(w, client, http.StatusInternalServerError, "protocol conversion target is not wired")
		sel.HandleOrDetached().Release()
		return http.StatusInternalServerError, nil, true, nil
	}
	upBody = p.bodyPatch(sel, patchKey, upBody)
	if target == domain.FormatGemini {
		// gemini 的模型在 URL、流式开关在 URL 动作：出网体不得带 model/stream
		// （spec §4.3 A4）。剥离必须在 bodyPatch **之后**（配置面看到的是完整体）。
		upBody = stripGeminiEnvelope(upBody)
	}
	data, code, errBody, upstreamErr := p.rawJSON(ctx, sel, path, authHeader, auth, upBody, r.Header, headerDecorator(sel, patchKey, cred))
	if upstreamErr != nil {
		return statusOf(upstreamErr), nil, false, upstreamErr
	}
	if code != 0 {
		return code, errBody, false, nil
	}
	// cc1h 仅 Anthropic target 有值（与流式同源的单遍扫描）；responses/chat target
	// 恒显式零值（上游无 TTL 明细信号，见 usageTuple 字面量的 cc1h）。
	// **写回只在各自分支内**：非 Anthropic 分支绝不覆盖已取到的值；`au` 在 switch
	// 前声明，供下方 tools 分支复用（原二次扫描已删除）。
	var au usageTuple
	switch target {
	case domain.FormatAnthropic:
		au = anthropicUsageFromResponse(data)
		it, ot, cr, cc, cc1h = au.it, au.ot, au.cr, au.cc, au.cc1h
	case domain.FormatOpenAIChat:
		it, ot, cr, cc = chatUsageFromResponse(data)
	case domain.FormatGemini:
		// 非流式：一个体就是全部 → 直接取归一结果（拦截响应已在提取层记 0）。
		it, ot, cr = geminiUsage(data).tuple()
	default:
		it, ot, cr, cc = responsesUsageFromResponse(data)
	}
	// 宿主工具/图片计数（非流式按 target，与流式同源）：Responses 目标过 imgOn 门；
	// Anthropic 目标取同帧 scanning 的 tools；chat 目标没有宿主工具信号。
	var (
		img   int64
		tools domain.ToolCallCounts
	)
	switch target {
	case domain.FormatOpenAIResponses:
		oc := respOutputCountsBody(data, respImageDetectOn(sel))
		img, tools = oc.Img, oc.toolCounts()
	case domain.FormatAnthropic:
		tools = au.tools
	}
	// 缓存写 TTL 明细只在 Anthropic target 有信号（spec R1.9 形式）：非 Anthropic
	// target 显式写 cc1h: 0，Anthropic target 写 anthropicUsageFromResponse 的变量。
	// 绑定失败与成功出口共用本构造点（两次 finish 之间这些分量不变）。
	var u usageTuple
	if target == domain.FormatAnthropic {
		u = usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: cc1h, calls: img, tools: tools}
	} else {
		u = usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: 0, calls: img, tools: tools}
	}
	conv, err := protoconv.ConvertResponse(data, c.dir)
	if err != nil {
		return http.StatusInternalServerError, nil, false, fmt.Errorf("protocol response conversion failed: %w", err)
	}
	if rm := sel.ClientResponseModel(reqModel); rm != "" {
		conv = rewriteResponseModelJSON(conv, rm)
	}
	// 同步绑定（W5）：Codex 凭据在上方已分流，Codex 不绑定续接。
	if c.dir == domain.ProtocolConvertRespToMess && p.cont != nil {
		if id := gjson.GetBytes(conv, "id").String(); id != "" {
			if ferr := p.contBind(ctx, contProtocolREST, id, groupID); ferr != nil {
				outcome := mergeDispatchBase(ctx, convertedOutcome(reqID, sel, reqModel, opTag, AttemptTiming{LatencyMS: time.Since(start).Milliseconds()}, AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}, ResultFailed, AttemptStatus(ferr.status), CommitUpstreamResponded, false, true, false))
				p.observeDispatchOutcome(ctx, outcome, nil)
				p.finish(ctx, start, sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, ferr.status, domain.ErrAbort, u, start)), outcome.Commit))
				writeErr(w, ferr)
				return ferr.status, nil, true, nil
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(conv)
	usage := AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}
	timing := AttemptTiming{LatencyMS: time.Since(start).Milliseconds()}
	outcome := mergeDispatchBase(ctx, convertedOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultSuccess, 200, CommitResponseStarted, true, true, false))
	health := &AttemptHealthEvent{Kind: rule.KindOK}
	p.observeDispatchOutcome(ctx, outcome, health)
	// 计费落账与日志由 p.finish 统一收口。
	p.finish(ctx, start, sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, 200, domain.ErrNone, u, start)), CommitResponseStarted))
	return 200, nil, true, nil
}

// callConvertedCodexResponses 协议转换路径命中 codex 凭证类型 + 目标协议 =
// openai-responses 时的上游调用：镜像 callCodexResponses 的入口前置（501 / ext
// 缺失语义与直连一致），再调 codex resp core——注入协议转换 output（响应经
// protoconv 反向映射回客户端协议 + 客户端模型回填；日志 Format 由 output 自报 =
// clientAndTargetOf 的 client 侧——与转换路径其余分支一致；计费不读 format）。
// outcome 取 codex 口径（CallerCodexHTTP / OpResponses，见 codexDispatchBase）。
func (p *Proxy) callConvertedCodexResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, body []byte, stream bool, dir domain.ProtocolConvert) (int, []byte, bool, error) {
	client, _ := clientAndTargetOf(dir)
	// 客户端请求模型（日志/回填口径）：转换后请求体经 ConvertRequest 保持 model。
	reqModel := gjson.GetBytes(body, "model").String()
	if p.codex == nil {
		// 适配层未装配（SetCodex 未调用）：显式 501（防 nil 误走凭据缺失 502）。
		o := mergeDispatchBase(ctx, codexDispatchBase(sel, reqModel, reqID, start, usageTuple{}, nil))
		o.Result = ResultFailed
		o.HTTPStatus = AttemptStatus(http.StatusNotImplemented)
		o.Commit = CommitUpstreamResponded
		o.Terminal = true
		o.BusinessFrameSent = false
		emitCodexOutcome(ctx, p, sel, o, &AttemptHealthEvent{Kind: rule.Kind5xx, ErrorMessage: errCodexResponsesNotIntegrated.msg})
		sel.HandleOrDetached().Release()
		p.recordRejected(ctx, reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, http.StatusNotImplemented, domain.ErrBilling, 0, usageTuple{}, start, errCodexResponsesNotIntegrated.msg)
		writeErr(w, errCodexResponsesNotIntegrated)
		return 0, nil, true, nil
	}
	if sel.Ext == nil {
		// 配置损坏（codex 账号必有 ext 行——快照缺 account_ext 行）：连接级错误
		// 转移（失败文本落盘，耗尽 502 语义）；不上报失效（与直连同语义）。
		return 0, nil, false, errCodexExtMissing
	}
	cred := sel.HandleOrDetached().Credential()
	cm := sel.ClientResponseModel(reqModel)
	// 与直连共用本跳出站传输，但绕过 callCodexResponses，不写原生传输头。
	if stream {
		// 转换车道不参与前置交接，使用本地写会话。
		plan := codexConvertedStreamPlan(dir, cm)
		ctx = plan.ws.Bind(ctx, sel.CodexResponsesTransport)
		return p.streamCodexResponsesCore(ctx, w, r, reqID, groupID, start, sel, reqModel, &cred, body, plan, responseDelivery{})
	}
	out := newCodexConvertedOutput(w, dir, cm)
	ctx = out.ws.Bind(ctx, sel.CodexResponsesTransport)
	return p.nonstreamCodexResponsesCore(ctx, r, reqID, groupID, start, sel, reqModel, &cred, body, out)
}

// convertedOpTag 转换方向对应的操作标签：由 domain.ProtocolConvert.Client()
// 的客户端协议经本地 client→OperationTag 映射得出（Chat→chat_completions、
// Anthropic→anthropic_messages、Responses→responses、未知/off→chat_completions，
// 与重构前 proxy 单点映射的 op 列逐一等价）。
func convertedOpTag(dir domain.ProtocolConvert) OperationTag {
	switch dir.Client() {
	case domain.FormatAnthropic:
		return OperationTag(domain.OpAnthropicMessages)
	case domain.FormatOpenAIResponses:
		return OperationTag(domain.OpResponses)
	}
	return OperationTag(domain.OpChatCompletions)
}

// clientAndTargetOf 转换方向的客户端/模板协议格式（方向合法性由枚举校验
// 保证；未知方向 → 客户端=模板=零值，仅防御）。
func clientAndTargetOf(dir domain.ProtocolConvert) (domain.RequestFormat, domain.RequestFormat) {
	return dir.Client(), dir.Target()
}

func convertedOutcome(reqID string, sel *api.Selection, reqModel string, op OperationTag, timing AttemptTiming, usage AttemptUsage, result AttemptResult, status AttemptStatus, commit CommitState, businessSent, terminal, malformed bool) AttemptOutcome {
	return syntheticOutcome(CallerConverted, reqID, sel, reqModel, op, timing, usage, result, status, commit, businessSent, terminal, malformed)
}

// geminiUpstreamPath gemini 上游路径：单一展开器 + 流式 `alt=sse` 拼接（唯一实现）。
//
// 拼接判据是 `strings.Contains(path, "?")` 选 `&`/`?`：`parseFullURL` 在第一个 `?`
// 切分，直接拼 `?alt=sse` 会得到 `…?x=1?alt=sse`（写面已拒绝覆盖值里自带 `alt=`）。
//
// 形参用展开器的原语（凭据类型 / 出站修饰 / 模型 / 流式）而不是 *api.Selection：
// 数据面契约位点（api.Selection 选择器数）由 spec §6.2 冻结为 94，新增泛型签名
// 会把锚点顶成 95——判据是"谁消费契约"必须可见，纯投影 helper 不该长一个位点。
func geminiUpstreamPath(ct credential.Type, up *domain.TemplateUpstream, model string, stream bool) string {
	path := domain.ExpandUpstreamPath(ct, up, model, stream)
	if !stream {
		return path
	}
	if strings.Contains(path, "?") {
		return path + "&alt=sse"
	}
	return path + "?alt=sse"
}

// stripGeminiEnvelope 出网前剥离 model/stream（gemini 的模型与流式开关都在 URL）。
//
// 转换体必须先带这两个字段：`reqModel`（日志/计费模型）与 `validateNonStreamBody`
// 都在**转换后**的体上读它们（spec §4.3 根因）；剥离点因此固定在两个 gemini 传输
// case 内部、`bodyPatch` 之后、出站调用之前。
func stripGeminiEnvelope(body []byte) []byte {
	// 原生请求通常没有顶层信封；只对确实存在的键执行重写（含 patch 新增的键）。
	for _, key := range [...]string{"model", "stream"} {
		if !gjson.GetBytes(body, key).Exists() {
			continue
		}
		if out, err := sjson.DeleteBytes(body, key); err == nil {
			body = out
		}
	}
	return body
}

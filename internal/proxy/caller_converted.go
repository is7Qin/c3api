// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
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
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// convertedCaller 是协议转换路径的 UpstreamCaller：请求体已由
// handleFormat 按方向转换（route.body，含 stream/model 字段），本实现按模板
// 协议调用上游（与 responsesCaller/anthropicCaller 同构），响应反向转换回
// 客户端协议：
//   - 流式：每帧经 protoconv.StreamMapper 映射后写出（sserelay Mapper；
//     OnEvent 仍见原始帧 → 用量提取与模板 caller 逐字同构）
//   - 非流式：上游响应 JSON 整体 ConvertResponse 转换
//
// 日志按客户端协议记录（buildLog format 参数 = 客户端格式——客户端视角的
// 请求格式）；用量提取仍按模板协议（上游字节不变）。
type convertedCaller struct {
	p   *Proxy
	dir domain.ProtocolConvert
}

// streamSupported 流式能力查询的间接层（测试可替换）：未接线的方向必须在这里
// fail-closed 成 400，而不是放行后给客户端一个 200 + 空流。
var streamSupported = protoconv.StreamSupported

// isChatSource 方向的上游是否为 chat（即“上游发的帧是 chat chunk”）。
// 三个方向成立（mess→chat / resp→chat / gemini→chat）；既有四方向均为 false
// ⇒ 它们完全不进 chat 相关分支，字节级行为零变化。
func isChatSource(dir domain.ProtocolConvert) bool {
	return dir == domain.ProtocolConvertMessToChat || dir == domain.ProtocolConvertRespToChat ||
		dir == domain.ProtocolConvertGeminiToChat
}

// needsTerminal 流末是否需要注入「终止帧」（sserelay 只在 cfg.Terminal != nil 时
// 才在干净 EOF 调它；源码在 `relay.go` 的 Terminal 分支）。
//
// 抽成命名函数只为**可断言**：这张布尔表决定"客户端在干净 EOF 能不能拿到终态"，
// 它是行为面而不是实现细节（spec resp-mess-to-gemini §4.8.2 / A9 用 12 方向 ×
// {装/不装} 的集合断言钉住它）。
//
// 四个条件，**逐条都有主**：
//   - `client == FormatGemini`：gemini 客户端方向（T1/T2a/T2b）的终态是 mapper 产
//     的裸 JSON 对象（含 JSON 数组模式的闭合），finishReason 缺席时必须补。**调用点
//     实际由前置的 `if client == FormatGemini` 分支安装**（那里还要 `gw.close` 与
//     `modelVersion` 改写）；本函数保留这条腿只是让谓词自洽（"客户端是否需要终态"
//     的完整真值），不表示走这条 else 分支；
//   - `client == FormatOpenAIResponses`：Responses 客户端方向（resp→mess /
//     resp→chat）的 response.completed 是唯一终态出口；
//   - `isChatSource(dir)`：chat 上游三方向的 `[DONE]`（上游可能不发就关流）；
//   - `client == Anthropic && target == Gemini`：**本切片新增**的两方向之一
//     （mess_to_gemini）。上游 gemini 的末帧不一定带 finishReason ⇒ 干净 EOF 时
//     message_stop 只能靠 Finish 补（缺了它客户端只看到半截流）。
//
// **禁止**放宽成"凡是 Anthropic 客户端都装"：那会给既有 `mess_to_resp` 新装
// terminal，而它的 Finish 分支没有 `m.done` 守卫、sserelay 调前也不查 `Done()`
// ⇒ 正常完成后 EOF 再发一遍 message_delta + message_stop（spec §13-C2）。
//
// 已知遗留（**本切片不修**，spec §11-14）：`chat_to_gemini`（client=chat、
// isChatSource=false）恒不装 ⇒ 干净 EOF 不补 finish/usage/[DONE]；修它会改 T3-0
// 已合入方向的流式尾部行为，需要单独切片 + A/B。
func needsTerminal(client domain.RequestFormat, target domain.RequestFormat, dir domain.ProtocolConvert) bool {
	return client == domain.FormatGemini ||
		client == domain.FormatOpenAIResponses ||
		isChatSource(dir) ||
		(client == domain.FormatAnthropic && target == domain.FormatGemini)
}

func (c *convertedCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	p := c.p
	client, target := clientAndTargetOf(c.dir)
	// 车道可观测（spec gemini-native-passthrough §5.2 / §14-E3）：gemini 客户端面
	// 走的是**转换**车道（组里没有可用 gemini 模板，原生直通选号失败后才兜底到
	// 这里），与 caller_gemini.go 的 `gemini_lane=native` 成对。字段值由
	// `geminiLane` 唯一格式化；只对 gemini 客户端记，其余 9 个方向的日志面零变化。
	// **只加 gemini_lane**（§7 授权集的唯一新增字段）：方向名不进日志——它与
	// gemini_action/gemini_lane 的值域不交叉，多写一个字段等于绕过 spec 的日志面
	// 裁决（A-M4）。
	if client == domain.FormatGemini {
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
		ctx, cancel := context.WithTimeoutCause(ctx, p.cfg.UpstreamStreamTimeout, errGatewayUpstreamTimeout)
		defer cancel()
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
		if resp.StatusCode != http.StatusOK {
			rb := readUpstreamBody(resp)
			resp.Body.Close()
			// 2xx-非-200 归一 502 再交 pipeline（attempt_outcome 拒绝 ResultFailed+2xx）。
			return streamUpstreamStatus(resp.StatusCode), rb, false, nil
		}
		// 客户端是 gemini 时两种编码（spec §5.4）：`?alt=sse` 走既有 SSE 车道；
		// 缺省是官方 **JSON 数组**——Content-Type: application/json、无 keepalive
		// 注释帧（`: keepalive` 会破坏 JSON）、首帧前 `[`、帧间 `,`、结束 `]`。
		// 分隔符唯一归属本分支（mapper 只产裸 JSON 对象）。
		gw := geminiFrameWriter{}
		isGemini := client == domain.FormatGemini
		if isGemini {
			gw.array = !geminiAltSSE(r)
		}
		interval := geminiStreamInterval(p.cfg.StreamKeepaliveInterval, gw.array)
		if gw.array {
			w.Header().Set("Content-Type", "application/json")
		} else {
			writeSSEHeaders(w)
		}
		out := sserelay.NewOutput(w, interval, sserelay.OutputOptions{Ctx: ctx, Cancel: cancel})
		defer out.Release()
		mapper := protoconv.NewStreamMapper(c.dir)
		var it, ot, cr, cc, cc1h int64
		// gemini 上游的累计用量状态（逐字段覆盖；其它目标不用它）。
		var gusage geminiUsageFields
		// 缓存写 TTL 跨帧状态（spec 2026-12-01-cache-ttl-billing R1.2，仅 Anthropic
		// target 有信号；其余 target finalize 恒 0）：明细只在 message_start，
		// delta 只有扁平 total → 帧内只合并，出口 finalize 一次。
		var cache anthropicCacheState
		// 宿主工具/图片计数（spec 2026-11-29 §4.3「转换车道按 target」）：
		// Responses 目标走 respStreamCounts（done 累加 / completed 取代，imgOn 门
		// 与原生车道同源）；Anthropic 目标走 usage.server_tool_use 按键 presence。
		counts := respStreamCounts{imgOn: respImageDetectOn(sel)}
		var aTools domain.ToolCallCounts
		// 首帧到达即记录 TTFT（写出前 seam）；用量仍按目标协议原始帧提取。
		var ttft *int64
		clientModel := sel.ClientResponseModel(reqModel)
		// 异步续接（仅 resp→mess 方向）：首个可续接映射结果 id 出现时快照入队
		// 一次。id 由 mapper 显式返回（BindableID），不从映射帧机械解析。
		var contEnqueued bool
		var lastDrop bool
		// 正常 EOF 的终止帧：chat 上游**可能不发 `data: [DONE]`** 就关流（截断、
		// 或某些实现在最后一帧后直接 FIN）。不给客户端补终止帧的后果：mess 侧
		// 永远收不到 message_stop、resp 侧永远收不到 response.completed，客户端
		// 只能靠超时判死。Finish 内部按 m.done 去重 ⇒ 与 [DONE] 恰好二选一。
		//
		// 客户端是 Responses 的方向（RespToMess：上游 Anthropic）**同样必须**注入：
		// Anthropic 干净 EOF 且没发 message_stop 时，转换车道之外没有任何兜底 ⇒
		// 客户端零终态（spec-responses-terminal-truth F3）。Finish 对不支持的方向
		// 返回 nil，多注入一个方向是安全的。
		//
		// I1：终止帧同样要过 rewriteConvertedFrames —— 它内部是
		// `response.completed.response.model`，不过这里就会被写成**上游**模型名，
		// 而同一流前面的帧（response.created 等）已是客户端模型名，客户端读到的
		// 模型名前后不一致。与 Mapper 分支同一处改写、同一判空。
		var terminal func() []byte
		if client == domain.FormatGemini {
			// gemini 客户端的终止帧同样是**裸 JSON 对象**（mapper 不写编码）：
			// 模型名改写走 rewriteResponseModelJSON（`modelVersion` 路径），帧编码
			// 交给 gw.close（数组模式下 `[DONE]` 已出终止帧时仍要闭合 `]`）。
			terminal = func() []byte {
				fin := mapper.Finish()
				if len(fin) > 0 && clientModel != "" {
					fin = rewriteResponseModelJSON(fin, clientModel)
				}
				return gw.close(fin)
			}
		} else if needsTerminal(client, target, c.dir) {
			terminal = func() []byte {
				fin := mapper.Finish()
				if len(fin) == 0 || clientModel == "" {
					return fin
				}
				return rewriteConvertedFrames(fin, clientModel)
			}
		}
		err = sserelay.Relay(ctx, w, resp.Body, sserelay.Config{
			Output:   out,
			Terminal: terminal,
			Mapper: func(ev sserelay.Event) ([]byte, bool) {
				mapped, drop := mapper.Map(string(ev.Event), ev.Data)
				lastDrop = drop
				if drop {
					return nil, true
				}
				if client == domain.FormatGemini {
					// 裸对象先改写 modelVersion，再按模式编码（SSE `data:` 行 /
					// JSON 数组分隔符）。
					if clientModel != "" {
						mapped = rewriteResponseModelJSON(mapped, clientModel)
					}
					return gw.frame(mapped), false
				}
				if clientModel != "" {
					mapped = rewriteConvertedFrames(mapped, clientModel)
				}
				return mapped, false
			},
			OnEvent: func(ev sserelay.Event) {
				// 采样与续接入队统一到写出前 seam（含 drop 帧仍回调；用量走原始帧）。
				if ttft == nil {
					ms := time.Since(start).Milliseconds()
					ttft = &ms
				}
				// 用量提取走原始帧（与模板 caller 逐字同构；映射只影响写出字节）。
				// 原始 ev.Data 在 StreamMapper 转换前提取，转换后改写不影响用量。
				// EventName：缺 event: 名帧按 data.type 推断（非规范上游）。
				switch target {
				case domain.FormatOpenAIResponses:
					// 宿主工具/图片计数 + usage：上游是 Responses，帧语义与原生
					// 车道同构。帧分类唯一一次（spec §4.10）——禁止在本分支复制
					// type 判据。
					info := classifyResponsesFrame(ev)
					counts.onFrame(info.Kind, ev.Data)
					// 终态两态都取用量：`response.incomplete`（流式截断）带的
					// usage 是这一轮**唯一**的用量，漏掉就等于计 0（spec
					// gemini-to-resp §6.3 的既有缺陷修正）。
					if info.Completed || info.Incomplete {
						if t, ok := responsesCompletedUsage(ev.Data); ok {
							it, ot, cr, cc = t.it, t.ot, t.cr, t.cc
						}
					}
				case domain.FormatAnthropic:
					switch string(ev.EventName()) {
					case "message_start":
						// 单遍扫描：明细键（5m/1h）在此帧进入 cache 状态；it/cr 取单帧值
						// （cc 在出口由 finalize 覆盖，避免漏掉 delta 扁平累计）。
						if f, ok := scanAnthropicUsageFrame(ev.Data, true); ok {
							it, cr = f.it, f.cr
							f.mergeCacheState(&cache)
							f.mergeToolUse(&aTools)
						}
					case "message_delta":
						// 先置 0：delta 帧缺 usage 时 ot 必须归零（不继承 start 值）。
						ot = 0
						// 单遍扫描：宿主工具 + 扁平 cache total；只合并、禁止帧内 finalize（R1.2）。
						if f, ok := scanAnthropicUsageFrame(ev.Data, false); ok {
							ot = f.ot
							f.mergeCacheState(&cache)
							f.mergeToolUse(&aTools)
						}
					}
				case domain.FormatOpenAIChat:
					// chat 用量只在末帧（choices:[] + usage 对象）出现；中间帧的
					// usage 键存在但值为 null —— chatStreamUsage 已内建存在判定。
					if t, ok := chatStreamUsage(ev.Data); ok {
						it, ot, cr, cc = t.it, t.ot, t.cr, t.cc
					}
				case domain.FormatGemini:
					// gemini 的 usageMetadata 是**累计值**：**逐字段**存在才覆盖、
					// 缺失保持（spec §4.6）。用一个"对象存在"开关是错的：末帧只回
					// promptTokenCount 会把已见到的输出清零（少收），缺
					// cachedContentTokenCount 会把净额还原成 gross（多收）。
					gusage.merge(geminiUsage(ev.Data))
					it, ot, cr = gusage.tuple()
				}
				// 续接入队（W4）：Codex 凭据在上方已分流到 callConvertedCodexResponses，
				// 此处只有 API key 账号；Codex 不绑定续接。
				if !lastDrop && !contEnqueued && p.contBindWired() && c.dir == domain.ProtocolConvertRespToMess {
					if id := mapper.BindableID(); id != "" {
						p.contEnqueue(ctx, contProtocolREST, id, groupID)
						contEnqueued = true
					}
				}
			},
		})
		resp.Body.Close()
		// 已见客户端终态（mapper 自产的 completed/failed）后上游尾块读错/多垃圾：
		// 客户端已拿到终态 ⇒ 不翻失败、不追加第二条终态（§3.3；写失败是客户端侧
		// 事实，仍走失败出口）。
		if terminalCloseOut(ctx, err, mapper.Done(), out.WriteFailed()) {
			// 【P6b】这是**第三个收尾点**：relay 只在 `err == nil` 时调
			// `cfg.Terminal`，所以「已发 `[DONE]` + 上游非常规终止」既没走
			// `gw.close` 也没走 `errFrame` ⇒ gemini 数组模式少收尾 `]`
			// （体成 `[{…},{…}` 且 200，`json.Valid=false`；A/B 各自实测复现）。
			// 只补分隔符、不补终止帧内容（终态已由 `[DONE]` 那帧交付），
			// `close` 的 `closed` 位保证与正常路径不会各写一次 `]`。
			if isGemini {
				gw.closeArrayIfNeeded(out)
			}
			err = nil
		}
		if ttft != nil {
			ctx = context.WithValue(ctx, ctxKeyTTFT{}, ttft)
		}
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
		if target == domain.FormatAnthropic {
			tools = aTools
			// 车道出口唯一一次归一（R1.2/R1.8）：失败/中止与流式成功出口共用同一
			// 状态。
			cc, cc1h = cache.finalize()
			u = usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: cc1h, calls: img, tools: tools}
		} else {
			u = usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: 0, calls: img, tools: tools}
		}
		usage := AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}
		timing := AttemptTiming{LatencyMS: time.Since(start).Milliseconds(), TTFTMS: ttft}
		if err != nil {
			// 统一出口判定（§3.7）：取消/写失败不补写；未提交交 pipeline；已提交写 SSE error。
			exit := classifyStreamExit(ctx, out, err, usage, ttft)
			if exit == streamExitUncommitted {
				// 未提交读取失败 → pipeline（handled=false，可 failover/写 JSON）
				// 网关预算到期（零帧）给错误打标记：pipeline 归类成 timeout（§3.1）。
				return statusOf(err), nil, false, markGatewayBudget(ctx, err)
			}
			// 已提交 / 写失败：唯一归因（§3 序 0a–0c + 1–5）。
			f := streamFailureOf(ctx, exit, err)
			// 交付事实快照（必须在补写 SSE error 帧之前）：补写失败会把 WriteFailed
			// 由 false 翻成 true，晚读会让同一次故障的取值漂移。
			framesSent, writeFailed := out.BusinessFrameSent(), out.WriteFailed()
			if exit != streamExitClientCancel && out.Committed() {
				if client == domain.FormatGemini {
					// 编码（含数组模式闭合 `]`）必须在 gw 实例上做：Terminal 在
					// err != nil 时不会被调用，闭合只能在这一步完成。
					geminiWriteStreamError(out, &gw, streamErrMessage(err), geminiErrorStatus(f))
				} else {
					writeClientStreamError(out, client, err, mapper.Done())
				}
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
			l.ErrorMessage = f.message()
			// 交付事实（唯一折算入口）：framesSent/writeFailed 取补写前快照，
			// clientCancel 由出口归因派生（0a/0c）。
			p.finish(sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
			return 0, nil, true, nil
		}
		usage = AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}
		timing = AttemptTiming{LatencyMS: time.Since(start).Milliseconds(), TTFTMS: ttft}
		outcome := mergeDispatchBase(ctx, convertedOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultSuccess, 200, CommitResponseStarted, true, true, false))
		health := &AttemptHealthEvent{Kind: rule.KindOK}
		p.observeDispatchOutcome(ctx, outcome, health)
		// 成功出口复用同一元组（total 由 buildLog 按分量合成，见上）。
		p.finish(sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, 200, domain.ErrNone, u, start)), CommitResponseStarted))
		return 200, nil, true, nil
	}

	reqModel := gjson.GetBytes(body, "model").String()
	var data []byte
	var it, ot, cr, cc, cc1h int64
	// 注：这里校验的是**转换后**的请求体（caller.go 先 ConvertRequest 再派发）。
	// 客户端原始体里的重复 model 键由转换器按 last-wins 收敛成单键，随后必然经过
	// setModel 改写成路由选定的 sel.Model（两者不同则改写，相同则本就一致），因此
	// 不存在「路由看首个、上游执行末个」的分叉；原生格式则在校验里直接拒掉重复键。
	if err := validateNonStreamBody(body); err != nil {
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
				p.finish(sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, ferr.status, domain.ErrAbort, u, start)), outcome.Commit))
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
	p.finish(sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, 200, domain.ErrNone, u, start)), CommitResponseStarted))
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
		p.recordRejected(r.Context(), reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), client, http.StatusNotImplemented, domain.ErrBilling, 0, usageTuple{}, start, errCodexResponsesNotIntegrated.msg)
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
	// 出站传输钉死 http：转换车道上游跑的是**转换后的 payload**，本轮 WS 臂只
	// 验证原生 responses 请求（sdkbridge 组合用例），未覆盖转换产物；钉 http
	// 让转换车道保持本轮唯一已验证的腿，而不是跟随模板开关走进未验证面。
	// 这也让本车道绕过 callCodexResponses ⇒ 天然不写生效传输头。
	if stream {
		return p.streamCodexResponsesCore(ctx, w, r, reqID, groupID, start, sel, reqModel, &cred, body, codexConvertedStreamPlan(dir, cm), domain.CodexResponsesTransportHTTP)
	}
	return p.nonstreamCodexResponsesCore(ctx, r, reqID, groupID, start, sel, reqModel, &cred, body, newCodexConvertedOutput(w, dir, cm), domain.CodexResponsesTransportHTTP)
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
	if len(body) == 0 {
		return body
	}
	// 两次 `sjson.DeleteBytes` = 两次整 body 复制（大 image_url data URL 时会到 MB
	// 级）。**为什么接受**：① sjson 没有多路径删除的公开 API，`{"a","b"}` / `|` 都不是
	// 它的路径语法（手写顶层键过滤就是热路径上的 JSON 手术，比两次复制更容易出错）；
	// ② 这份 body 本来就在内存里（转换产物），复制是 O(n) 常数因子的搬运，不是放大；
	// ③ 第一次删除后的 body 更短，第二次复制更小。若将来出现超大请求的实测证据，
	// 再在 domain 层抽一个「顶层键过滤器」单点（三向共用），不要在传输层就地手写。
	if out, err := sjson.DeleteBytes(body, "model"); err == nil {
		body = out
	}
	if out, err := sjson.DeleteBytes(body, "stream"); err == nil {
		body = out
	}
	return body
}

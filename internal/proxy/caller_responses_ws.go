// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/aiclient"
)

// wsDialTimeout 上游 WS 握手（TCP 连接 + 101 升级往返）等待上限：黑洞上游
// （接受 TCP 不回 101）此前无界等待——failover 循环内永久阻塞（并发槽占用 +
// goroutine 泄漏）。超时按连接级错误转移（code=0 → 既有 failover 分类路径；
// wrapped ctx 取消不向上传播 → 不落 499）。取值 15s 远大于正常握手时长
// （同区机房往返 << 1s），正常路径零变化；与既有 aiclient.go UpstreamTimeout
// wrap 同级（每 attempt 一次，非每帧）。var 而非 const：测试缩短注入
// （黑洞用例，spec gate Minor 3）。
var wsDialTimeout = 15 * time.Second

// --- resp-ws 通用编排（openai-responses-ws 格式） ---
// 独立文件（用户拍板文件边界：codex 相关处理不散落现有 caller/forward 文件）。
// resp-ws = 通用能力：任何模板 supported_formats 含 resp-ws 即可用，1:1 透传。
// 编排语义与 SSE caller 同构：鉴权/门禁/选号/failover/记录复用骨架组件，差异
// 只在传输面（WS 升级 + 双向事件帧转发 + usage 嗅探 + 心跳）。
//
// 热路径纪律（架构定稿 §5）：流式中间帧零解析直转——账目分层：网关层零解析
// 零分配（帧分类只走 `responses_frame.go` 的 `classifyResponsesFrame`——
// wire 前缀快路 + `scanKeyValue` 回退的单遍字节扫描、精确 type 判定，无子串
// 预筛；用量只认 `usageTerminal()` = completed|incomplete）；库层
// （coder/websocket）每帧 io.ReadAll 物化 + permessage-deflate 往返属库内
// 账目，非网关责任。终态帧（completed/incomplete/failed）才触发轮收尾；
// 首帧（response.create = 请求帧）才做模型改写
// （ModelMapping 语义，与 setModel 同构）——也是 图像剥离的帧级预处理点。

const (
	// responsesWSFirstFrameTimeout 升级后首个请求帧（response.create）等待上限：
	// 客户端连接后不发帧即断/挂死 → 记 abort 收尾。选号在前帧读之后，挂死
	// 不占账号并发槽。真实客户端（codex）连接即发帧。可配置化留待模板 ext。
	responsesWSFirstFrameTimeout = 60 * time.Second
	// responsesWSHeartbeatInterval 网关作为 WS 客户端向上游的心跳间隔（长连接
	// 保活 + 上游失联探测；服务端侧客户端 ping 由库自动回 pong，无编排）。
	// SSE 无心跳 → 依赖 UpstreamStreamTimeout 兜底；WS 有心跳 → 无整体超时。
	responsesWSHeartbeatInterval = 30 * time.Second
	// responsesWSPongTimeout 心跳 pong 等待上限：超时 = 上游失联/停滞 →
	// 按上游错误收尾（与 SSE 上游停滞同语义）。
	responsesWSPongTimeout = 10 * time.Second
	// responsesWSReadLimit 单帧读取上限（16MB）：库默认 32KB 放不下
	// response.completed 全量响应帧；读侧上界防恶意超大帧拖垮内存。
	responsesWSReadLimit = 16 << 20
	// responsesWSCloseTimeout 错误帧写出/关闭传播超时（对侧不读不回应时防挂死）。
	responsesWSCloseTimeout = 5 * time.Second
)

// One client-side limit covers the initial request, queued reader and relay.
// Keep the upstream response cap independent of base64 input expansion.
func responsesWSClientReadLimit(maxBodySize int64) int64 {
	return min(max(maxBodySize, responsesWSReadLimit), 64<<20)
}

// HandleResponsesWS 处理 resp-ws 升级请求（/v1/responses 带 upgrade 头——
// 真实客户端无 /ws 后缀，WS 与 POST /v1/responses 同路径，按协议分流）。
// 与 handleFormat 同构：guardPipeline（鉴权 → 额度/余额预检 → 两级并发门禁
// → 限流，见 pipeline.go）→ 升级 → 首帧（= 请求体）→ 模型提取 → 选号 →
// failoverLoop（wsAttempt + wsSink，precheck=true）→ 双向 relay（usage 嗅探）
// → 记录。差异段留本文件：
//   - 无 HTTP body：请求体 = 升级后首个 WS 帧（response.create）
//   - 选号在首帧之后（模型来自首帧；挂死不占账号槽）
//   - 本地拒绝在升级后无 HTTP 状态码 → 错误事件帧承载（wsWriteError）
//   - 门禁覆盖整个长会话：guard 释放 defer 到 relay 结束（同现状语义）
func (p *Proxy) HandleResponsesWS(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := newReqID()
	r, rm, _, ok := p.guardPipeline(w, r, domain.FormatOpenAIResponsesWS, reqID, start, true)
	if !ok {
		return
	}
	// 门禁释放：先释并发门禁后减 inflight（与现状 defer LIFO 同序）；defer 到
	// relay 会话结束——门禁覆盖整个长会话（同现状语义）。
	defer p.inflight.Add(-1)
	defer rm.releaseGate()
	groupID := rm.meta.GroupID

	if !isWebSocketUpgrade(r) {
		// 本地拒绝（无记录，同 invalid JSON 语义）
		writeErr(w, errUpgradeRequired)
		return
	}
	client, err := aiclient.AcceptResponsesWS(w, r)
	if err != nil {
		return // Accept 已写出 4xx（非升级请求已在上方拦截，此处罕见）
	}
	// 对端存活归传输层：keepalive 策略统一在入口 listener 声明
	// （cmd/server/main.go ListenConfig），hijacked 连接继承之。对端死亡 →
	// 内核断言连接失效 → client-loop Read 报错 → 既有 abort 分类链。
	// relay 状态机保持纯字节搬运+分类，不做任何存活推断。
	// hijacked 连接不受 http.Server Shutdown/Close 管——登记进注册表，
	// 停机时 CloseNow 确定性收尾（会话走正常 classify→finish→Record 落账）。
	p.registerWS(client)
	defer p.unregisterWS(client)
	// 兜底关闭：正常路径已显式 Close（关闭握手）；CloseNow 免握手等待
	// （对侧已死/异常时 defer 不拖 5s 关闭握手超时）。
	defer rm.closeWS(client)
	client.SetReadLimit(responsesWSClientReadLimit(p.cfg.MaxBodySize))

	// 首个请求帧：升级后客户端发 response.create（模型/输入都在这帧）。
	// 读帧超时防挂死；超时/断开 → 记 499 abort（无上游接触、无账号槽占用）。
	firstCtx, firstCancel := context.WithTimeout(r.Context(), responsesWSFirstFrameTimeout)
	firstTyp, first, err := client.Read(firstCtx)
	firstCancel()
	if err != nil {
		// 交付事实：首帧都没收到 ⇒ 一帧未写。历史行为把这条 abort 行计入放行侧
		// （§5.2「沿用今天 abort 对同状态的口径」）——保持 sent_ambiguous，不改变
		// 既有分表成员资格（tokens 恒 0 ⇒ cost 0，不动钱）。
		p.record(r.Context(), reqID, groupID, 0, "", "", domain.FormatOpenAIResponsesWS, statusClientClosedRequest, domain.ErrAbort, CommitSentAmbiguous, 0, usageTuple{}, start)
		return
	}
	// 首帧必须是合法 JSON：扫描器（duplicateTopLevelKey）与 gjson 都以 json.Valid
	// 为前置假设，畸形帧在这里直接拒（同 HTTP 入口语义：400 无记录），否则
	// 「结构非法」会退化成「model 提取为空 → 路由 fail-closed」，错误面更模糊。
	if !json.Valid(first) {
		wsWriteError(client, "invalid request body: invalid JSON", false)
		return
	}
	// 顶层重复的 model/stream：与 HTTP 入口（caller.go 的 JSON 分支）同一条规则——
	// 路由与改写按首个取值、上游多按末个生效，重复键会让「批准 A、执行 B」。此处
	// 是选号与拨号**之前**的最后一个无副作用窗口：没有账号槽、没有上游消费、没有
	// 计费行，拒绝只需一个错误帧（与 service_tier 类型错误同轨，无记录）。
	if k := duplicateTopLevelKey(first, sensitiveBodyKeys); k != "" {
		wsWriteError(client, "invalid request body: duplicate "+k+" key", false)
		return
	}
	reqModel := gjson.GetBytes(first, "model").String()
	// 粘性键与对话标识（spec §5.1）：升级请求头 + 首帧；首帧的体值原始切片由
	// 亲和取值同时给出（同一组键、同一顺序），零新增分配。
	rm.setWSEntryIdentity(r.Header, first)

	// 硬续接（WS 面，Codex/BPS 除外）：首帧 previous_response_id 在计划就绪后解析绑定并钉选
	// 账号（route class 取计划规范身份，与 create 侧绑定键同源）；解析失败
	// fail-closed（错误帧承载，无 HTTP 码），零上游拨号。
	contPrevID, prevAmbiguous := firstPreviousResponseID(first)

	// service_tier 归一化 + 转发策略（首帧读后、Select 前——与 HTTP
	// handleFormat 的 strip/reject 同位置，均先于选号；codex 分流在后，首帧
	// 字节在共享点不被改写——strip 标记于此处、执行于 wsAttempt 首帧预处理
	// 点，codex 路径零变化）。类型错误 → 400 错误帧无记录（同 HTTP，ErrBilling
	// 只用于 reject）；reject → 错误帧 + ErrBilling 记录，不升级。归一化 tier
	// 补入已入 ctx 的 reqMeta（HTTP 同机制——logWithCtx 消费链四 buildLog 调用
	// 点 + 首帧失败路径全自动覆盖）→ BillingTier 恒非空（无显式 tier 落
	// "auto"）；非计费路径 hasTier=false → 恒空。
	//
	// 分组级强制覆盖决议在计费块之外（billing 关闭也注入）：命中时跳过全局
	// strip/reject 并以强制档位记录计费；首帧定档由 prepareWSFirstFrame 执行。
	rm.forceTier, rm.forceWire, rm.forceHit = resolveForcedTier(rm.meta.ServiceTierForce, reqModel)
	var stripTier bool
	if p.bill != nil {
		tier, err := extractTier(first)
		if err != nil {
			wsWriteError(client, "invalid request body: "+err.Error(), false)
			return
		}
		rm.tier = tier
		rm.hasTier = true
		if rm.forceHit {
			rm.tier = rm.forceTier
		} else if (tier == billing.TierPriority || tier == billing.TierFlex || tier == billing.TierFast || tier == billing.TierUltrafast) && p.bill.TierPolicy != nil {
			switch p.appliedTierPolicy(rm) {
			case billing.TierPolicyStrip:
				stripTier = true // 标记：调用方预处理点（wsAttempt）删除该字段
			case billing.TierPolicyReject:
				wsWriteError(client, errServiceTierRejected.msg, false)
				p.recordRejected(r.Context(), reqID, groupID, 0, reqModel, "", domain.FormatOpenAIResponsesWS, http.StatusBadRequest, domain.ErrBilling, 0, usageTuple{}, start, errServiceTierRejected.msg)
				return
			}
		}
	}

	// 首帧校验后才准入账号。WS 只走直连；续接政策、精确钉选和预算与 REST 共用。
	in := p.firstRoute(r, rm, reqID, reqModel, cap(first))
	in.prevID, in.prevAmbiguous = contPrevID, prevAmbiguous
	in.protocol, in.client = contProtocolWS, client
	in.media, err = inspectMedia(first, domain.FormatOpenAIResponsesWS, p.filesEnabled())
	if err != nil {
		_ = writeCodexInvalidBodyFrameMessage(r.Context(), client, err.Error())
		wsCloseAfterError(client, false)
		return
	}
	d := p.admitFirst(&in)
	defer d.release()
	if d.err == nil && d.local == nil {
		p.admitContinuation(&in, &d)
	}
	queued := rm.pendingWS() != nil
	if !p.promoteFirst(&in, &d) {
		p.rejectFirst(nil, &in, &d, start)
		if d.local == errAdmissionCancelled {
			return
		}
		if d.local == errContAmbiguous || d.local == errMediaUnsupported || d.local == errFileHeaders || (len(in.media.files) > 0 && d.local != nil) {
			_ = writeWSLocalError(r.Context(), client, d.local.status, d.local.msg)
			wsCloseAfterError(client, queued)
			return
		}
		msg := selectErrorMessage(d.err)
		if d.local != nil {
			msg = d.local.msg
		}
		wsWriteError(client, msg, queued)
		return
	}
	if queued && p.wsConns != nil {
		p.wsConns.promote(client)
	}

	// failover 循环（共享骨架，见 pipeline.go）：precheck=true（resp-ws 保留
	// chat 价预检照常执行——纯 image 价模型经 resp 出图会被
	// 既有预检 402，接受，职责边界清晰；共享 helper 只对 images 格式切换）；
	// 4xx 透传统一走循环分类（finish + wsSink 错误帧，emOr 语义保持）；耗尽
	// 固定文案由 wsSink 承载（WS 无 Retry-After/429 语义）。codex 拨号分类
	//（handleCodexDialError 的 stop 分支——501/fatal/4xx 已收尾）留在
	// wsAttempt 内（不统一 codex 4xx 收尾差异：分类代码位置 + 错误文本来源）。
	p.failoverLoopWithPlan(w, r, domain.FormatOpenAIResponsesWS, reqID, groupID, start, reqModel, nil, d.sel, d.plan, d.attempt,
		attemptState{client: client, firstTyp: firstTyp, first: first, stripTier: stripTier, forcedTier: rm.forceWire,
			wsQueued: queued, hardContinuation: d.binding != nil || len(in.files) != 0},
		p.wsAttempt, p.wsSink, true)
}

// wsAttempt HandleResponsesWS 的 attempt 实现（struct 方法 + 接口引用——不用
// 闭包；无状态单例，per-request 差异（client/首帧/strip 标记）经 attemptState
// 流入，热路径零新增分配）。差异段：codex 拨号分流（dialCodexWS +
// handleCodexDialError）与静态拨号（credentialFor + ResponsesWSDial）、relay
// （首帧模型改写在拨号前按当次 sel 预处理；relayWS 合一骨架 + 双传输适配
// aiclientTransport 与 *sdkbridge.Stream——双向帧透传 + usage 嗅探 + codex 每帧判死钩子）。
// 错误文本回传（分通道）：4xx respBody 只放上游 body message（无则空——
// 帧侧 wsSink emOr 回退固定网关文案），dialErr 全文走 callErr 通道（循环 4xx
// 分支以 callErr 回退落盘保全文）；0/5xx/429 保持 msg 归一兜底（上游 message
// → dialErr 文本回退——纯落盘用途，不达用户帧）；**code==0 也回传 dialErr**
// （M3：typed retry matrix 的 not_sent+network 判据要求 callErr 非 nil，吞掉
// 会让代理/网络失败不迁移；循环本身不为 code==0 代发 Warn，gate Minor 2b 不变）。
type wsAttempt struct{ p *Proxy }

func (a *wsAttempt) call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, body []byte, st attemptState) (int, []byte, http.Header, bool, error) {
	// 当前 hdr 恒 nil，未回收上游 Header，仅 fallback 生效；后续扩展透传后替换为真实透传
	// 循环的 dispatch ctx 携带唯一 owner 观测：relay/reportWSOutcome 经
	// r.Context() 取用（handled=true 终态由 caller 侧完成观测）。
	r = r.WithContext(ctx)
	p := a.p
	if credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
		// codex 独立 relay 变体：SDK Dial 路径——快照派生 cred 直供
		// 适配层（不经 credentialFor 单字符串路径：codex 凭据为复合结构
		// oauth_token+refresh_token+expires_at+pat+accountID，单字符串契约表
		// 达不了——注册表未注册 codex 类型，见 dialCodexWS 注释），伪装四元
		// 组 + 心跳单源全部在 dialCodexWS 与 *sdkbridge.Stream（codex_responses_ws.go /
		// sdkbridge/stream.go）；
		// 该面**不递任何客户端头**（spec §12：只发 SDK 自己写的头），故不存在"头部族剥离清单"这种东西。
		// 首帧按**当次** sel 改写模型（故障转移换号时映射可能不同）；同一份字节
		// 既给拨号（握手头与 Turn.First 的依据）又给 relay 写出——二者必须逐字节相同。
		frame := prepareWSFirstFrame(st, sel, reqModel, false)
		up, prep, facts, dialErr := p.dialCodexWS(r, sel, frame, st.retryDeadline)
		if dialErr == nil {
			// frameHook：每帧判死嗅探（唯一跨边界点——读帧成功后、usage
			// 嗅探与 client.Write 前调用，即 relayWS 的 frameHook 调用序）；
			// 判死帧照常透传客户端（错误事件属业务流），会话随后由上游关闭帧
			// 自然收尾。事件带**本次连接的来源凭据句柄**（prep）：旧连接的判死帧
			// 不得毒化管理面刚换上的新凭据 Auth。闭包捕获 p/prep——每 relay
			// 一次分配（与 reqMeta/logCtx 同级），非每帧。
			frameHook := func(f []byte) {
				if fatal := sniffCodexWSDeath(f); fatal != nil {
					p.codex.FatalPrepared(prep, fatal)
				}
			}
			var tr wsRelayTransport = up // *sdkbridge.Stream 结构化满足 wsRelayTransport（同一次接口跳，未新增层）
			if p.codexWSTransportWrap != nil {
				tr = p.codexWSTransportWrap(tr)
			}
			// 首帧判死预读（账号级终止的唯一"未交付"窗口）：这条连接的**第一帧**
			// 就是判死帧时，零业务字节已交付 ⇒ 请求换号还能成，所以不把错误帧写给
			// 客户端，直接作废本跳、把致命错误交回循环（typed retry matrix 决定换
			// 不换）。不是判死帧就把那一帧原样缓冲回放，relay 行为零变化。
			//
			// 读失败（超时/断流）也走同一条出口：零帧未交付，分类归循环（code 0 →
			// zeroStatusFailureClass 分 timeout/network），与首帧转发失败同档。
			buf := &bufferedTransport{wsRelayTransport: tr}
			// 首帧必须先出网：上游只有收到 response.create 才会回第一帧。转发失败
			// 与 relayWS 内的同一路径等价（not-sent 可重试）。
			if fwErr := relayWSFirstFrame(buf, r, st.firstTyp, frame); fwErr != nil {
				return p.codexFirstFrameFailed(r, reqID, groupID, start, sel, reqModel, st.client, fwErr)
			}
			fatalFrame, peekErr := buf.peekFirstFrame(ctx)
			if fatalFrame != nil {
				// 死亡上报（与 relay 内 frameHook 唯一跨边界点同一调用，来源句柄
				// 仍是本次连接的 prep）
				p.codex.FatalPrepared(prep, fatalFrame)
				return statusOf(fatalFrame), upstreamBody(fatalFrame), nil, false, fatalFrame
			}
			if peekErr != nil {
				return 0, []byte(domain.TruncateErrMsg(peekErr.Error())), nil, false, peekErr
			}
			// first=nil：首帧已在上方转发（预读需要它先出网）。clientFrameHook 显式
			// nil：codex 面是 SDK 车道，不消费模板 request_patch（spec §3 矩阵）。
			handled, fwErr := p.relayWS(st.client, buf, nil, frameHook, r, reqID, groupID, start, sel, reqModel, st.firstTyp, nil)
			if handled {
				return 0, nil, nil, true, nil
			}
			return p.codexFirstFrameFailed(r, reqID, groupID, start, sel, reqModel, st.client, fwErr)
		}
		// 拨号前早退均返回空句柄。收尾会释放选号、关闭客户端，先冻结资格和行标记。
		eligible := prep != (sdkbridge.Prepared{}) && ctx.Err() == nil
		rowXID := api.SnapshotRowXID(sel)
		if stop, code, msg, callErr := p.handleCodexDialError(r, reqID, groupID, start, sel, reqModel, st.client, dialErr); stop {
			// 501/本地拒绝/4xx 已收尾（错误帧与记录已落），请求终止不再转移
			if eligible {
				p.codex.ObserveResponses403(prep, dialErr, reqID, rowXID, sdkbridge.WSDial, domain.CodexResponsesTransportWS, facts)
			}
			return 0, nil, nil, true, nil
		} else {
			// 429/5xx/网络错误/**账号级终止**走 failover 转移，分类与冷却由循环
			// 统一处理（观测归 observeDispatchFailure）。callErr 必须带上：
			// 账号级终止的判据就是它（sdkbridge.IsFatal），吞掉会让账号死亡退化成
			// 一次普通连接失败。
			return code, []byte(msg), nil, false, withCodexAdvice(callErr, sdkbridge.ResponsesRetryAdvice(callErr))
		}
	}
	if credential.ChannelOf(sel.CredentialType) == credential.ChannelBPS {
		if p.bps == nil {
			p.rejectBPSWS(st.client, r, reqID, groupID, start, sel, reqModel)
			return 0, nil, nil, true, nil
		}
		cred := sel.HandleOrDetached().Credential()
		prepared, err := p.bps.Prepare(ctx, sdkbridge.BPSRequestSource{Credential: cred, Format: domain.FormatOpenAIResponsesWS, Egress: sel.Egress, Transport: sel.CodexResponsesTransport})
		if err != nil {
			if isBPSLocalReject(err) {
				p.finishBPSLocalReject(r.Context(), reqID, groupID, start, sel, reqModel, domain.FormatOpenAIResponsesWS)
				st.writeWSError(sdkbridge.BPSLocalRejectMessage(err))
				return 0, nil, nil, true, nil
			}
			return p.bpsWSError(reqID, sel, reqModel, err)
		}
		defer prepared.Close()
		frame := prepareWSFirstFrame(st, sel, reqModel, true)
		dialCtx, cancel := wsDialContext(r.Context(), st.retryDeadline)
		up, dialErr := prepared.DialFrame(dialCtx, frame)
		dialErr = markGatewayBudget(dialCtx, dialErr)
		cancel()
		if dialErr != nil {
			if isBPSLocalReject(dialErr) {
				p.finishBPSLocalReject(r.Context(), reqID, groupID, start, sel, reqModel, domain.FormatOpenAIResponsesWS)
				st.writeWSError(sdkbridge.BPSLocalRejectMessage(dialErr))
				return 0, nil, nil, true, nil
			}
			return p.bpsWSError(reqID, sel, reqModel, dialErr)
		}
		// clientFrameHook / frameHook 均显式 nil：BPS 面是 SDK 车道，不消费模板
		// request_patch（spec §3 矩阵），上游帧观测由 SDK 适配层自理。
		handled, fwErr := p.relayWS(st.client, up, nil, nil, r, reqID, groupID, start, sel, reqModel, st.firstTyp, nil)
		if handled {
			return 0, nil, nil, true, nil
		}
		code, safe := bpsErrorResponse(fwErr)
		return code, []byte(safe.Error()), nil, false, safe
	}
	cred, err := p.credentialFor(sel)
	if err != nil {
		// 凭据获取失败，上游未消费记 not-sent 可重试，未见业务帧（观测归循环）
		return 0, []byte(domain.TruncateErrMsg(err.Error())), nil, false, err
	}
	// 拨号超时上限（黑洞上游接受 TCP 不回 101 → 无界等待占死并发槽）：wrapped
	// ctx 取消不向上传播（原 r.Context() 未取消）→ 超时按连接级错误转移
	// （code=0 → failoverLoop 既有分类），不落 499；客户端中途取消随
	// r.Context() 同时取消 → 499 语义不变。每 attempt 一次（与 aiclient
	// UpstreamTimeout wrap 同级），非每帧。
	ctx, cancel := wsDialContext(r.Context(), st.retryDeadline)
	// 握手装饰（spec §7.2，P4）：全局层 → 格式层 openai-responses-ws 的头应用在
	// aiclient 写完网关 Authorization / Responses-Websockets **之后**（wsHeaderDecorator
	// 是 aiclient 的末步回调），Host 落 DialOptions.Host，{api_key} 用当次 attempt
	// 原始 cred 展开。无配置返回 nil（快路径）；failover 每 attempt 重算。
	up, resp, dialErr := p.clients.ResponsesWSDial(ctx, sel.TemplateID, sel.BaseURL, targetPath(sel, pathKeyResponsesWS, defaultPathResponsesWS), cred, aiclient.RelayHeaders(r.Header), sel.Egress.HTTP(), wsHeaderDecorator(sel, patchKeyResponsesWS, cred))
	dialErr = markGatewayBudget(ctx, dialErr)
	cancel()
	if dialErr == nil {
		// 首帧模型改写、stripTier 删除与强制档位注入都在调用方预处理
		// （prepareWSFirstFrame，relayWS 原样写出）。
		first := prepareWSFirstFrame(st, sel, reqModel, true)
		// 首帧 body patch（spec §7.2/§10 P4）：严格在既有变换（模型改写 / stripTier /
		// 强制档位注入）**之后**、出网之前执行一次；静态车道首帧不参与 dial，这里改好
		// 的字节只由 relayWS(first) 写出（不得双写/双 patch）。
		first = p.bodyPatch(sel, patchKeyResponsesWS, first)
		// clientFrameHook：仅后续客户端帧里的 response.create 才 body patch，
		// response.cancel 等控制帧原样（nil = 无配置快路径）；frameHook（上游帧观测）
		// 静态 key 面显式 nil——判死嗅探只属 codex 面。
		handled, fwErr := p.relayWS(st.client, newAiclientTransport(up), p.wsClientFrameHook(sel), nil, r, reqID, groupID, start, sel, reqModel, st.firstTyp, first)
		if handled {
			return 0, nil, nil, true, nil
		}
		fwMsg := firstFrameFailMsg(fwErr)
		// 首帧未写出表示上游尚未消费请求，保留 not-sent/retryable 语义；业务帧写出后不得迁移。
		// 观测归循环统一（observeDispatchFailure：code 0 → not_sent failed）。
		return 0, []byte(fwMsg), nil, false, errors.New(fwMsg)
	}
	// 拨号失败分类：按状态码分流，4xx 分通道，5xx 保留原码，非标准码归连接级
	// （观测归循环统一：pipelineOutcome 按 code 给出 upstream_responded/not_sent
	// 与 terminal 语义，与既有 WS 拨号分类一致）。
	code := 0
	var msg string
	if resp != nil {
		code = resp.StatusCode
		msg = upstreamErrMsg(readUpstreamBody(resp))
		_ = resp.Body.Close()
	}
	if code >= 400 && code < 500 {
		// 4xx 分通道：用户面仅上游 message，dialErr 仅落盘，帧侧回退固定文案
		return code, []byte(msg), nil, false, dialErr
	}
	if msg == "" {
		msg = dialErr.Error()
	}
	if code < 400 || code >= 600 {
		// 连接级或非标准拒绝：code 归 0（not_sent 语义）——**dialErr 必须交给循环**。
		// 此前这里 return nil 把拨号错误吞成"无错误"：typed retry matrix 的判据是
		// `code==0 && callErr != nil`（retryOutcomeForAttempt），吞掉后 terminal 恒
		// true ⇒ 不迁移（WS 面的代理失败/拒连因此不会 failover，只剩原地重试）。
		// HTTP 面的同一处置是 caller 直接 `return ..., err`；此处对齐成一致语义
		// （spec §5.1 最后一行：WS 面不得吞 dialErr）。文案不变（msg 已是 dialErr
		// 全文），且循环对 code==0 不代发 Warn（既有 gate Minor 2b 保持）。
		code = 0
		return code, []byte(msg), nil, false, dialErr
	}
	return code, []byte(msg), nil, false, nil
}

func (p *Proxy) bpsWSError(reqID string, sel *api.Selection, reqModel string, err error) (int, []byte, http.Header, bool, error) {
	code, safe := bpsErrorResponse(err)
	// codex WS 面同样优先用上游 error.message；没有正文才退回固定句。
	msg := safe.Error()
	if m := domain.TruncateErrMsg(upstreamErrMsg(upstreamBody(err))); m != "" {
		msg = m
	}
	return code, []byte(msg), nil, false, safe
}

// aiclientTransport 上游侧 *websocket.Conn 的 wsRelayTransport 适配（aiclient
// 路径）：typ 语义逐方法透传（Write/Read 携 typ 原样往返）；构造器执行
// SetReadLimit（沿用原 relay 骨架读限首行语义
// ——16MB 读限不能丢，回落库默认 32KB 会拒 response.completed 全量帧）。
type aiclientTransport struct{ up *websocket.Conn }

// newAiclientTransport 构造适配层并应用读限（原 relay 骨架读限首行语义——gate
// 阻断项：读限不得随重构丢失）。
func newAiclientTransport(up *websocket.Conn) *aiclientTransport {
	up.SetReadLimit(responsesWSReadLimit)
	return &aiclientTransport{up: up}
}

func (t *aiclientTransport) Write(ctx context.Context, typ websocket.MessageType, frame []byte) error {
	return t.up.Write(ctx, typ, frame)
}

func (t *aiclientTransport) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	return t.up.Read(ctx)
}

func (t *aiclientTransport) Ping(ctx context.Context) error { return t.up.Ping(ctx) }

func (t *aiclientTransport) Close(code websocket.StatusCode, reason string) error {
	return t.up.Close(code, reason)
}

func (t *aiclientTransport) CloseNow() { t.up.CloseNow() }

// isNormalWSClose 正常结束的关闭帧（1000 正常 / 1001 离开——上游完成流后关闭）。
func isNormalWSClose(err error) bool {
	var ce websocket.CloseError
	return errors.As(err, &ce) && isNormalWSCloseCode(ce.Code)
}

// isNormalWSCloseCode 正常结束的关闭码（1000 正常 / 1001 离开）。
func isNormalWSCloseCode(code websocket.StatusCode) bool {
	return code == websocket.StatusNormalClosure || code == websocket.StatusGoingAway
}

// relayEnd 关闭路径分类结果（relayClassify 纯函数输出，编排据此收尾）。
type relayEnd int

const (
	// relayEndUpstreamClosed 上游正常关闭（1000/1001）——流已完成，成功收尾。
	relayEndUpstreamClosed relayEnd = iota
	// relayEndClientAbort 客户端断开/关闭——上游已消费请求，记录但不计冷却。
	relayEndClientAbort
	// relayEndUpstreamError 上游错误关闭/网络错误/心跳失联——计冷却。
	relayEndUpstreamError
)

// relayClassify 错误分类（spec-commit-state-and-round-billing §3 归因表）：
// 先看「本轮是否已读到终态帧」（completed），再看谁先结束。
//
// completed == true 时恒为完成（§3 表第一行）：客户端能收到终态帧，说明网关已
// 读到本轮终态，之后是谁先断（客户端干净关 1000 / 客户端裸断 / 上游收尾关闭）
// 都不改归属。旧实现只判「上游关闭码是否正常」，于是**客户端读完就断**（干净关闭
// 1000、或裸断）落到 `case clientErr != nil` → relayEndClientAbort，把一次完整
// 交付记成「已中止」。修法不是区分 1000 与裸断（两者都是客户端侧结束），而是
// 按「本轮是否已读到终态帧」判——未读到才是 abort。
//
// completed == false 时维持既有槽位优先级：上游正常关闭码 → 完成；客户端断开 →
// abort；其余（上游错误关闭/网络错误/心跳失联）→ 错误。约定：至少一个槽非 nil
// （首退者必记录）。
//
// completed 由调用方在 up-loop 内用**既有**的 isResponsesCompleted 判定后传入
// （ws_relay.go），本函数不重新解析帧。
func relayClassify(upClose *websocket.CloseError, upErr, clientErr, pingErr error, completed bool) (relayEnd, error) {
	switch {
	case completed:
		return relayEndUpstreamClosed, nil
	case upClose != nil && isNormalWSCloseCode(upClose.Code):
		return relayEndUpstreamClosed, nil
	case clientErr != nil:
		return relayEndClientAbort, clientErr
	default:
		abortErr := upErr
		if abortErr == nil {
			abortErr = pingErr
		}
		// typed-nil 陷阱（本行守卫是修 bug 的，不是多余判断）：把 nil 的
		// *websocket.CloseError 直接装进 error 接口会得到**非 nil 接口**，
		// 下游 causeMessage/err.Error() 会在 nil 接收者上调用值方法立即 panic
		// （历史事故：三个槽全空 + completed=false 时）。因此只有真实关闭帧
		// （指针非 nil）才进兜底诊断槽。
		if abortErr == nil && upClose != nil {
			abortErr = upClose
		}
		return relayEndUpstreamError, abortErr
	}
}

// wsCloseStatus 从错误提取对端关闭码（非关闭帧错误 → 内部错误 1011，传播语义）。
func wsCloseStatus(err error) websocket.StatusCode {
	if ce, ok := errors.AsType[websocket.CloseError](err); ok {
		return ce.Code
	}
	return websocket.StatusInternalError
}

// isWebSocketUpgrade 升级请求判定（coder/websocket 未导出该检查，与库内
// Accept 的校验同构：Connection 头含 Upgrade token 且 Upgrade 头含
// websocket token，均大小写不敏感、逗号分隔）。路由与编排共用。
func isWebSocketUpgrade(r *http.Request) bool {
	return headerHasToken(r.Header, "Connection", "Upgrade") &&
		headerHasToken(r.Header, "Upgrade", "websocket")
}

// headerHasToken 头值按逗号拆 token 匹配（RFC 7230 列表语义；case-insensitive）。
func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// wsWriteError 向已升级客户端发送 error 事件帧后关闭（WS 无 HTTP 状态码，
// 拒绝语义经事件帧承载；客户端按 Responses WS 协议渲染）。写/关超时防挂死
// （responsesWSCloseTimeout 写超时 + 库内 5s 关闭握手超时）。
func wsWriteError(client *websocket.Conn, msg string, queued bool) {
	ctx, cancel := context.WithTimeout(context.Background(), responsesWSCloseTimeout)
	defer cancel()
	_ = client.Write(ctx, websocket.MessageText, wsErrorFrame(msg))
	wsCloseAfterError(client, queued)
}

// 仅 relay 前错误。排队连接的 Reader 可能还在等消息头、或已拿到不完整的载荷；
// Close 会等握手并尝试读完载荷，所以留给入口 defer CloseNow + join。
func wsCloseAfterError(client *websocket.Conn, queued bool) {
	if !queued {
		_ = client.Close(websocket.StatusNormalClosure, "")
	}
}

// codexFirstFrameFailed Codex 首帧转发失败收口（wsAttempt codex 分支）：
//   - SDK 本地拒绝（§5.4，首帧不能整形）→ 客户端错误：错误帧 + 400 记录，
//     handled=true，不分类不转移（上游连接已由 relayWSFirstFrame CloseNow）。
//     Dial 已按同一份首帧字节整形过，当前 SDK 下本分支只作防御。
//   - 其余 → 首帧未写出表示上游尚未消费请求，保留 not-sent/retryable 语义；观测
//     归循环统一（observeDispatchFailure：code 0 → not_sent failed）。
func (p *Proxy) codexFirstFrameFailed(r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, client *websocket.Conn, fwErr error) (int, []byte, http.Header, bool, error) {
	if isCodexInvalidBody(fwErr) {
		p.rejectCodexWSInvalidBody(r, reqID, groupID, start, sel, reqModel, client, fwErr)
		return 0, nil, nil, true, nil
	}
	fwMsg := firstFrameFailMsg(fwErr)
	return 0, []byte(fwMsg), nil, false, errors.New(fwMsg)
}

// firstFrameFailMsg 首帧转发失败的截断文本（空错误文本回退固定文案）。
func firstFrameFailMsg(err error) string {
	var msg string
	if err != nil {
		msg = domain.TruncateErrMsg(err.Error())
	}
	return emOr(msg, "upstream first frame write failed")
}

// emOr 取非空错误文本（4xx 透传：上游 body message 优先，缺省回退网关文案）。
func emOr(msg, fallback string) string {
	if msg == "" {
		return fallback
	}
	return msg
}

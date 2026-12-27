// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/protoconv"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/pkg/logx"
)

var convertRequest = protoconv.ConvertRequest

// forwardRoute 一次转发的路由信息（格式 + 调用器 + 请求体）：默认 = 客户端
// 格式直连（零转换）；协议转换命中时替换为模板协议路由（格式/调用器/
// 已转换请求体）。failover 循环按 route 重选号（模板协议），日志仍按客户端
// 协议记录（buildLog format 参数不变）。
type forwardRoute struct {
	format domain.RequestFormat
	caller UpstreamCaller
	body   []byte
}

// convertedRoute 组协议转换方向集合 → （模板协议格式, 转换方向）：仅当配置方向
// 的客户端协议与本次请求格式一致才返回转换（其余请求格式不受影响）；空集合
// （off）→ 无。多方向按客户端格式命中第一个匹配方向——同客户端格式多方向已被
// 创建/更新校验拒绝（service），至多命中一个。只补差语义的缺口判定（客户端
// 协议无路由或无可用账号）由调用方负责。
func convertedRoute(converts []domain.ProtocolConvert, client domain.RequestFormat) (domain.RequestFormat, domain.ProtocolConvert, bool) {
	for _, pc := range converts {
		if c := pc.Client(); c != "" && c == client {
			return pc.Target(), pc, true
		}
	}
	return "", "", false
}

// newReqID 生成 32 位 hex 请求 ID（仅日志关联键，DB 无格式约束；math/rand/v2
// 免 crypto/rand syscall——非安全用途，GC 削减）。
func newReqID() string {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], rand.Uint64())
	binary.LittleEndian.PutUint64(b[8:16], rand.Uint64())
	return hex.EncodeToString(b[:])
}

// UpstreamCaller 一格式一实现：完成单次上游调用（含流式写出、客户端断开判定
// 与 usage 记录）。记录职责全在 caller（finish/buildLog/recordStreamAbort/
// MarkResult 直接可用）；骨架只做 code 分支（429/5xx 转移、4xx
// 透传记录）、handled 短路与耗尽 record。凭据值经 aiclient 格式方法传入
// （头名 aiclient 内组装，正交延续）。
//
// ctx 携带准入元数据、派发观测和本跳预算；r 是原始传输请求，只从 r.Context() 判客户端断连。
// 语义：
//   - handled == true → 请求已处理完毕（成功/客户端断开/流中止已记录；本地拒绝
//     已写出无记录），不可转移。仅已归因的流内 4xx 可携带 code + 本跳读错
//     （respBody=nil）供骨架观测后返回；其余终态直接返回。
//   - handled == false → 骨架接手分类、记录及重试决策，不代表上游未收到请求。
//     respBody 只放上游拒绝内容或明确的协议拒绝；只有非零状态且非账号判死
//     才能按规则透传。err 保留原始原因链，供分类和诊断，不用作公开文案。
//   - 例外（首字节前客户端断连，分类正确性）：code==0 且 r.Context().Err()!=nil
//     （客户端已断开）→ 记 499+ErrAbort 立即返回——不 failover、不 MarkResult、
//     不冷却（否则连接级误分类把无辜账号冷却 + failover 空转）。
type UpstreamCaller interface {
	Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64,
		start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (code int, respBody []byte, handled bool, err error)
}

// deliveryAwareCaller 窄可选接口（spec sse-predelivery-failover §13 B1）：仅
// Responses 车道（responsesCaller）实现，接受 per-request 交付事实，供车道本地
// 拒绝面（BPS 未装配/Prepare 失败/本地拒绝、codex 未装配/本地拒绝）在 wire 已被
// 网关心跳提交时改只写 SSE 错误帧。**不改 UpstreamCaller.Call 签名**；delivery
// 经参数流入，绝不在共享单例（forward.go 注册的 &responsesCaller{p}）上存字段
// （CI 无 -race，数据竞争不会被抓）。
type deliveryAwareCaller interface {
	CallWithDelivery(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64,
		start time.Time, sel *api.Selection, cred string, body []byte, stream bool, delivery *streamDelivery) (code int, respBody []byte, handled bool, err error)
}

// callUpstream 派发一次上游调用（chatAttempt.call 三处统一入口）：只有
// delivery 非 nil 且 caller 实现窄可选接口时才走 CallWithDelivery；其余格式的
// delivery 恒 nil ⇒ 原 UpstreamCaller.Call 路径（零新增行为/分配）。
func callUpstream(caller UpstreamCaller, ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool, delivery *streamDelivery) (int, []byte, bool, error) {
	if delivery != nil {
		if dc, ok := caller.(deliveryAwareCaller); ok {
			return dc.CallWithDelivery(ctx, w, r, reqID, groupID, start, sel, cred, body, stream, delivery)
		}
	}
	return caller.Call(ctx, w, r, reqID, groupID, start, sel, cred, body, stream)
}

// extractTier normalizes only the projected first WS tier. Billing-disabled
// requests still skip this type check.
func extractTier(raw []byte) (billing.Tier, error) {
	tierVal := gjson.ParseBytes(raw)
	if tierVal.Type != gjson.String && tierVal.Type != gjson.Null {
		return billing.TierAuto, errors.New("service_tier must be a string")
	}
	return billing.NormalizeTier(tierVal.String()), nil
}

// formatParams 入口的**格式参数**（只有 gemini 客户端面有非零值）：
//   - Model：`/v1beta/models/{model}:generateContent` 的 URL 段模型名（Gemini 的
//     模型在 URL 而非 body，且必须在转换前注入 body.model）；
//   - Stream：URL 后缀（`...:streamGenerateContent`）表达的 stream 意图。
//
// 四格式入口恒传零值 `formatParams{}`，判别只许用 `fp.Model != "" || fp.Stream != nil`
// （禁按 format 猜——零值判别让"四格式零行为变化"成为结构性事实而不是约定）。
type formatParams struct {
	Model  string
	Stream *bool
}

// handleFormat 通用转发入口（openai-chat/openai-responses/anthropic/openai-
// images 四格式共用——从原 HandleXxx 提取）：guardPipeline（绑定 reqMeta → 鉴权 →
// 组资格 → quota → 余额预检 → 两级并发门禁 → 限流，见 pipeline.go）→ 读体 →
// json.Valid + scanRequestFields 单遍查重和提取顶层字段 → 选号 →
// failoverLoop（chatAttempt + httpSink，precheck=true）→ 耗尽记录写出。差异段
// 留本文件：读请求阶段（multipart 分支/JSON 字段/tier 策略）与 convertedRoute
// 转换补差（chat 专属，不抽象）。门禁热路径全部内存原子（零 DB 零锁——复核仅
// 预算耗尽的 key 触发，额度边缘低频慢路径）；release 与 quota 扣减在请求结束
// 统一完成。
func (p *Proxy) handleFormat(format domain.RequestFormat, w http.ResponseWriter, r *http.Request) {
	// 四格式零变化：零值 formatParams 走完全相同的路径（唯一编排）。
	p.handleFormatWith(format, formatParams{}, w, r)
}

// handleFormatWith 带格式参数的唯一编排（gemini 客户端面用；四格式经 handleFormat
// 传零值进来）。函数体与原 handleFormat 逐字一致，仅在读体阶段把 fp 透传下去。
func (p *Proxy) handleFormatWith(format domain.RequestFormat, fp formatParams, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := newReqID()
	ctx, rm, _, ok := p.guardPipeline(w, r, format, reqID, start, true)
	if !ok {
		return
	}
	// 门禁释放：先释并发门禁后减 inflight（与现状 defer LIFO 同序——release
	// 合并两者的展开形态，见 guardPipeline 注释）。
	defer p.inflight.Add(-1)
	defer rm.releaseGate()
	groupID := rm.meta.GroupID

	reqModel, stream, body, hints, ok := p.readAndParseFormatBody(ctx, format, fp, w, r, rm, reqID, groupID, start)
	if !ok {
		return
	}

	// 硬续接（仅 Responses，Codex/BPS 凭据除外）：previous_response_id 把派生钉死在
	// 产出该响应的账号上。普通请求（无续接键、其余全部格式）续接零 Redis；
	// Codex 会话路径的 Redis 访问由 SDK 会话簿按设计 §3 发生（本副本命中时
	// 零 Redis，回写由会话簿 worker 异步批量完成），不在此处。解析在计划就绪后
	// 执行（route class 取计划规范身份，与 create 侧绑定键同源），失败一律
	// fail-closed（missing/expired→410、Redis 不可用→503），零上游拨号。
	// 路由信息：格式 + 调用器 + 请求体。默认 = 客户端格式直连（零转换）；
	// images 端点按请求路径选调用器（generations/edits 上游子路径不同）；
	// 协议转换（只补差）命中时整体替换为模板协议路由。
	route := forwardRoute{format: format, caller: p.callers[format], body: body}
	if format == domain.FormatOpenAIImages {
		route.caller = p.imagesCallerFor(r)
	}

	in := p.firstRoute(ctx, r, rm, reqID, reqModel, cap(body))
	in.protocol, in.entered = contProtocolREST, start
	in.skipDirect = route.caller == nil // 有路由、未注册 caller 时只准走转换补差。
	var err error
	in.media, err = inspectMedia(body, format, p.filesEnabled())
	if err != nil {
		writeInvalidRequestError(w, format, http.StatusBadRequest, err.Error())
		return
	}
	in.prevID, in.prevAmbiguous = hints.previous.materialize(body)
	_, in.fallback, _ = convertedRoute(rm.meta.ProtocolConverts, format)
	if format == domain.FormatOpenAIChat && in.fallback == domain.ProtocolConvertChatToResp && !rm.HasAffinity && !rm.hasConv {
		in.prefixMessages = hints.messages
	}
	if ic, ok := route.caller.(*imagesCaller); ok {
		in.ref = scheduler.RouteRefForOp(groupID, string(format), reqModel, ic.operationTag())
	}
	d := p.admitFirst(&in)
	if d.err != nil || d.local != nil {
		p.rejectFirst(w, &in, &d, start)
		return
	}
	defer d.release()
	// 入口已决定 strip；等有可用路由后再改写，不为等待另存一份请求体。
	if rm.tierAction == tierStripped {
		var err error
		if route.body, err = stripServiceTier(body); err != nil {
			if !p.releaseForLocalError(w, &in, &d, start) {
				return
			}
			writeMessageOnlyError(w, format, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
	}
	baseBody, baseTier := route.body, rm.tier
prepareRoute:
	if conv := d.conversion; conv != "" {
		rm.plainModel = false // The converted wire body has its own model.
		// 只在转换前注入 URL 模型，且覆盖为字符串（转换器只读字符串 model）。
		var cerr error
		if fp.Model != "" {
			route.body, cerr = sjson.SetBytes(route.body, "model", fp.Model)
		}
		if cerr == nil {
			route.body, cerr = convertRequest(route.body, conv)
		}
		if cerr != nil {
			if !p.releaseForLocalError(w, &in, &d, start) {
				return
			}
			switch {
			case errors.Is(cerr, protoconv.ErrUnsupportedDirection):
				writeMessageOnlyError(w, format, http.StatusBadRequest, "protocol conversion direction is not supported")
			case errors.Is(cerr, protoconv.ErrStatefulFields):
				writeInvalidRequestError(w, format, http.StatusBadRequest, cerr.Error())
			default:
				writeMessageOnlyError(w, format, http.StatusBadRequest, "invalid request body: protocol conversion failed: "+cerr.Error())
			}
			return
		}
		route.format, route.caller = conv.Target(), p.convCallers[conv]
		if route.caller == nil {
			if !p.releaseForLocalError(w, &in, &d, start) {
				return
			}
			writeMessageOnlyError(w, format, http.StatusInternalServerError, "protocol conversion caller is not wired")
			return
		}
	}
	// 分组级强制覆盖：命中请求在路由定稿后单点注入（唯一注入原语），并让计费
	// 看到同一有效档位；强制优先于全局 policy。延迟到这里的策略（最终可能落在
	// responses 的命中请求）在最终路由非 responses 时按客户端档位落地三态。
	if wire := rm.forcedWire(); wire != "" {
		if route.format == domain.FormatOpenAIResponses {
			route.body = forceServiceTier(route.body, wire)
			if p.bill != nil {
				rm.tier = rm.forceTier
			}
			if p.log.DebugEnabled() {
				p.log.Debug("service_tier forced",
					logx.Int64("group_id", groupID), logx.String("model", reqModel), logx.String("tier", wire))
			}
		} else if rm.forceDefer {
			// rm.tier 已是客户端档位（仅四档且 policy 非空才可能延迟到此处）。
			switch p.appliedTierPolicy(rm) {
			case billing.TierPolicyStrip:
				if b, serr := stripServiceTier(route.body); serr == nil {
					route.body = b
				}
			case billing.TierPolicyReject:
				if !p.releaseForLocalError(w, &in, &d, start) {
					return
				}
				writeErr(w, errServiceTierRejected)
				p.recordRejected(ctx, reqID, groupID, 0, reqModel, "", format, http.StatusBadRequest, domain.ErrBilling, 0, usageTuple{}, start, errServiceTierRejected.msg)
				return
			}
		}
	}
	// 续接与派发后退避按实际容量计。两种标识借用同一原体，改写后最多加计一次。
	in.size = cap(route.body)
	if (rm.convBody != nil || rm.bpsBody != nil) && len(route.body) > 0 && &route.body[0] != &body[0] {
		in.size += cap(body)
	}
	if in.prevID != "" || in.prevAmbiguous {
		p.admitContinuation(&in, &d)
	}
	if scheduler.QuotaSource(d.sel).Due() {
		p.reviewFirst(&in, &d, route.body, stream)
		if d.sel != nil && route.format == format && d.conversion != "" {
			// The direct lane lost review. Only its ordinary conversion fallback
			// remains; do not leak the forced Responses tier into that lane.
			route.body, rm.tier = baseBody, baseTier
			goto prepareRoute
		}
	}
	if !p.promoteFirst(&in, &d) {
		p.rejectFirst(w, &in, &d, start)
		return
	}
	if in.size > cap(route.body) && !rm.hasConv {
		// 改写后只有 BPS 标识借用原体：续接等待已结束，留摘要供换号，不让长流挂住两份体。
		rm.bpsReuseKey()
		in.size = cap(route.body)
	}

	// failover 循环（共享骨架，见 pipeline.go）：precheck=true（chat/resp/
	// anthropic/images 走缺价预检）；尾部推进走入口编译计划（选号时已按
	// route.format 绑定路由，协议转换命中即目标路由）；记录仍按客户端
	// format（buildLog 参数不变）。差异状态按值传入 attemptState（零分配
	// ——attempt/sink 为 New 构造单例）。
	st := attemptState{format: format, routeFormat: route.format, caller: route.caller, stream: stream, retained: in.size, hardContinuation: d.binding != nil || len(in.files) != 0}
	// 交付事实只在 Responses 流式请求上分配（spec sse-predelivery-failover §4）：
	// 只有两条 Responses 流式车道（codex HTTP 直连 / 原生透传）会开前置交接，
	// 其余格式/WS 保持 nil（既有零分配形态不变）。
	if format == domain.FormatOpenAIResponses && stream {
		st.delivery = &streamDelivery{}
	}
	p.failoverLoopWithPlan(ctx, w, r, format, reqID, groupID, start, reqModel, route.body, d.sel, d.plan, d.attempt,
		st,
		p.chatAttempt, p.httpSink, true)
}

// readAndParseFormatBody 读请求体并解析格式差异段（multipart / JSON 校验、查重、取值及 tier 策略）。
// 仅 Chat 可随 body 借用原始 messages 数组。okParsed=false 表示已写出错误响应。
func (p *Proxy) readAndParseFormatBody(ctx context.Context, format domain.RequestFormat, fp formatParams, w http.ResponseWriter, r *http.Request, rm *reqMeta, reqID string, groupID int64, start time.Time) (reqModel string, stream bool, body []byte, hints ingressHints, okParsed bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, p.cfg.MaxBodySize))
	if err != nil {
		// 保**哨兵指针**（不新造 formatError）：errBodies 的预编码表按指针命中，
		// 新造对象会让非 gemini 的字节面漂移（A16），gemini 也才能拿到 413 码。
		writeGatewayTypeError(w, format, errBody)
		return
	}
	// Gemini 生成请求（只有该入口传非零 fp）：model 和 stream 由 URL 决定。
	// 只取显式头做路由亲和，不借用 messages，也不设置对话标识。
	if fp.Model != "" || fp.Stream != nil {
		reqModel, stream, body, okParsed = p.readGeminiFormatBody(body, fp, w)
		if okParsed {
			rm.setEntryIdentity(r.Header, nil, domain.FormatGemini)
		}
		return
	}
	// images 端点专用 body 分支：multipart 跳过 json.Valid 硬门
	// 与 gjson 顶层提取（下述 JSON 校验/stream 探测/body 重写对 multipart
	// 全部失效——multipart 字节对 json.Valid 必然 false，撞门即误杀）；model
	// 从 form 字段取；图片文件原样透传（不解析内容）；不做
	// setModel/setStreamAndModel JSON 重写（form model 字段原样透传，spec
	// §5.1 声明）。JSON 形态照常：model/stream 顶层提取 + service_tier 归一化。
	if format == domain.FormatOpenAIImages && isMultipartForm(r.Header.Get("Content-Type")) {
		reqModel = imagesMultipartModel(body, r.Header.Get("Content-Type"))
		// stream 恒 false：multipart 无流式形态（stream 探测仅 JSON 路径）
	} else {
		// SDK v1.x 参数里没有 Stream 字段（流式由 NewStreaming 在请求选项层注入
		// "stream": true），故从原始请求体探测 stream 标志决定走流式还是非流式。
		// json.Valid 校验后，在查重的同一遍提取 stream、model、service_tier 和身份键。
		// 值判定与现状 gjson Type 校验语义精确等价：stream 非 bool/null、model/
		// service_tier 非 string/null → 400（显式 null 与缺失等同零值语义，与
		// encoding/json 一致；字符串形态经 decodeUnicodeEscapes 取值）。400 响应
		// 消息文案随校验方式变化（无测试断言原文；错误码/无记录/Select 前无
		// 并发槽语义逐字不变）。
		if !json.Valid(body) {
			writeMessageOnlyError(w, format, http.StatusBadRequest, "invalid request body: invalid JSON")
			return
		}
		// 顶层重复的 model/stream 一律拒：路由与改写按**首个**取值，而上游多按
		// **末个**生效 ⇒ `{"model":"allowed","model":"other"}` 会被批准成
		// allowed、改写因首值已达标而短路、上游却执行 other，模型白名单与计价被
		// 绕过。放在这里而不是各 caller：这是唯一的 JSON 入口，流式/非流式、原生/
		// 转换、codex 与图片 JSON 一次覆盖（multipart 分支在 if 外，形态无此问题）。
		var vals [6][]byte
		var dup string
		dup, hints = scanRequestFields(body, format, &vals)
		if dup != "" {
			writeMessageOnlyError(w, format, http.StatusBadRequest, "invalid request body: duplicate "+dup+" key")
			return
		}
		streamRaw, modelRaw, tierRaw := vals[0], vals[1], vals[2]
		// 粘性键与对话标识：头用规范形键直接查 map，体复用已取的原始值切片。
		// 协议转换车道同样用这里算好的原始头体。零新增分配。
		rm.setEntryIdentity(r.Header, vals[3:], format)
		if format == domain.FormatOpenAIResponses {
			if rm.headerKey == 0 {
				rm.bpsBody, rm.bpsSource = explicitBodyID(hints.bps[0], hints.bps[1])
			}
			hints.bps = [2][]byte{} // Only the selected borrow may survive entry.
		}
		switch {
		case streamRaw == nil || bytes.Equal(streamRaw, falseBytes) || bytes.Equal(streamRaw, nullBytes):
			stream = false
		case bytes.Equal(streamRaw, trueBytes):
			stream = true
		default:
			writeMessageOnlyError(w, format, http.StatusBadRequest, "invalid request body: stream must be a boolean")
			return
		}
		modelVal, ok := parseStringValue(modelRaw)
		if !ok {
			writeMessageOnlyError(w, format, http.StatusBadRequest, "invalid request body: model must be a string")
			return
		}
		reqModel = string(modelVal)
		rm.plainModel = reqModel != "" && bytes.IndexByte(modelRaw, '\\') < 0
		tierVal, ok := parseStringValue(tierRaw)
		if !ok {
			writeMessageOnlyError(w, format, http.StatusBadRequest, "invalid request body: service_tier must be a string")
			return
		}
		tier := billing.NormalizeTier(string(tierVal))
		// 分组级 service_tier 强制覆盖决议（与计费装配无关：billing 关闭也记录
		// 命中，注入照走）。最终上游格式由路由决定 → 是否强制只在路由定稿后生效。
		rm.forceTier = resolveForcedTier(rm.meta.ServiceTierForce, reqModel)
		// service_tier 归一化 + 转发策略（计费启用才处理；auto/空/未知恒透传）：
		// strip → 转发体删该字段；reject → 直接 400（记 ErrBilling，不转发）。
		// 命中强制且最终可能落在 responses → 策略延迟到路由定稿后（阶段 B 由强制
		// 覆盖，或最终非 responses 时按客户端档位落地三态）。
		// 归一化 tier 原地补入 reqMeta（非计费路径 hasTier=false → BillingTier 恒空）。
		if p.bill != nil {
			rm.tier = tier
			rm.hasTier = true
			if (tier == billing.TierPriority || tier == billing.TierFlex || tier == billing.TierFast || tier == billing.TierUltrafast) && p.bill.TierPolicy != nil {
				if rm.forceTier != billing.TierAuto && canReachResponses(format, rm.meta.ProtocolConverts) {
					rm.forceDefer = true
				} else if p.appliedTierPolicy(rm) == billing.TierPolicyReject {
					writeErr(w, errServiceTierRejected)
					p.recordRejected(ctx, reqID, groupID, 0, reqModel, "", format, http.StatusBadRequest, domain.ErrBilling, 0, usageTuple{}, start, errServiceTierRejected.msg)
					return
				}
			}
		}
	}
	return reqModel, stream, body, hints, true
}

// 同一构造期政策位决定是否推迟亲和溢出和是否需要解析绑定。
func mayRequireBinding(prevID string, plan api.AttemptPlan) bool {
	return prevID != "" && plan.ContinuationIncompatible()
}

// resolveContinuationBinding 续接解析（REST 与 WS 共用）：
//   - 计划的候选**全都支持**服务端续接（今天 = 纯 Codex 组）→ (nil, nil)，根本不
//     解析：Codex 不写续接绑定，这组请求不可能命中，也就不查 Redis，续接存储故障时
//     同样放行（不 503）；previous_response_id 留在请求里交给 SDK；
//   - 否则照常先 contResolve——命中 → 返回绑定，admitContinuation 精确钉选（API key 产出的
//     id 在首个预留为 Codex 时仍钉回原账号）；
//   - 未命中（missing/expired）且首个预留 sel 是 Codex → (nil, nil)：不 410、
//     hardContinuation=false，previous_response_id 交给 SDK；续接 store 未装配同理
//     （不可能有绑定）；
//   - 未命中且首个预留不是 Codex → 照旧 410；Redis 不可用 → 503（混合组无法判断
//     是否存在 API key 绑定；放行会让 Codex 静默丢弃该 id、模型静默丢上下文，
//     fail-closed 优先）。
//
// 判据读的是计划上的**构造期政策位**（plan.ContinuationIncompatible），不是控制面
// 谓词：结论在编译期按逐 Type 能力位算好、构造期一次拷进计划，数据面只读一位
// （spec §9：政策构造期定型，数据面不回调控制面）。
func (p *Proxy) resolveContinuationBinding(in *firstRoute, sel *api.Selection, plan *scheduler.AttemptPlan, attempt api.Attempt) (*continuation.Binding, *formatError) {
	if in.prevAmbiguous {
		if credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
			return nil, nil // let the SDK validate the original body; no static retry
		}
		return nil, errContAmbiguous
	}
	if !mayRequireBinding(in.prevID, plan) {
		return nil, nil
	}
	codexFirst := credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex
	if codexFirst && p.cont == nil {
		return nil, nil
	}
	b, ferr := p.contResolve(in.ctx, in.identity.UserID, in.ref.GroupID, in.protocol, in.prevID, attempt)
	if ferr == errContNotFound && codexFirst {
		return nil, nil
	}
	return b, ferr
}

// chatAttempt handleFormat 的 attempt 实现（覆盖 chat/responses/anthropic/
// images 四格式——共用同一循环骨架；无状态单例，per-request 差异经
// attemptState 流入）。差异段：codex images 分流（按当轮 sel.CredentialType）、
// credentialFor、caller.Call、Warn 文案（"upstream connection failure"——两版
// 本保留不统一，循环不代发）。
type chatAttempt struct{ p *Proxy }

// A converted Responses request uses the same scope as a direct one. Other
// accounts on this plan must still receive the original logical input.
func (st attemptState) acceptsInputCorrection(sel *api.Selection) bool {
	return st.routeFormat == domain.FormatOpenAIResponses && st.client == nil && sel != nil &&
		credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex
}

func (a *chatAttempt) call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, body []byte, st attemptState) (int, []byte, http.Header, bool, error) {
	// UpstreamCaller.Call 不返回响应头。Codex Responses 的等待提示随调用错误交给
	// 骨架，未覆写的 429 按剩余秒数向上取整，无有效正等待时间才回退到 1 秒。
	// codex 分流落位（§2，B 的 501 骨架）：images 端点 codex-oauth/
	// codex-pat 模板选号命中 → codexImagesCaller（GenerateImage 非流式 /
	// GenerateImageStream 流式 已接——caller 内 stream 分支同签名直赋）。
	// 适配层未装配（SetCodex nil）→ 501 显式拒绝，不让凭据缺失路径误报
	// 502/network。caller 每轮自 st.caller 起算 = 天然复位：
	// 混合类型组 failover 跨类型换账号（codex 失败 → api_key 尝试）时复用旧
	// codexImagesCaller 会把健康 api_key 账号路由到 Ext=nil 空凭据路径
	// （502 + 错误率污染 + 无谓失效上报 account 0）。
	caller := st.caller
	if st.routeFormat == domain.FormatOpenAIImages && credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
		caller = a.p.codexImagesFor(r)
	}
	// 凭据每轮取：尾部 Select 后 Selection 变化，凭据随账号；
	// 循环外取一次会把旧账号 key 发给新账号上游。codex 类型跳过单字符串
	// credentialFor（单字符串契约表达不了复合凭据；codexImagesCaller 按
	// sel.Ext 派生 AccountCredential 直供适配层）。
	var (
		code     int
		respBody []byte
		handled  bool
		callErr  error
	)
	switch credential.ChannelOf(sel.CredentialType) {
	case credential.ChannelCodex:
		code, respBody, handled, callErr = callUpstream(caller, ctx, w, r, reqID, groupID, start, sel, "", body, st.stream, st.delivery)
	case credential.ChannelBPS:
		if st.format != domain.FormatOpenAIResponses || st.routeFormat != domain.FormatOpenAIResponses {
			a.p.rejectBPSHTTP(ctx, w, reqID, groupID, start, sel, reqModel, st.format, st.delivery)
			return 0, nil, nil, true, nil
		}
		code, respBody, handled, callErr = callUpstream(caller, ctx, w, r, reqID, groupID, start, sel, "", body, st.stream, st.delivery)
	default:
		cred, err := a.p.credentialFor(sel)
		if err != nil {
			return 0, nil, nil, false, err // 凭据错误按网络错误处理（等价现状 try* 内 false,0,nil → 耗尽 ErrNetwork）
		}
		// err 保留（部署故障修复：错误文本落盘）：code 承载分类（0=连接级/
		// 凭据错、4xx、429、5xx），callErr 提供 err.Error() 文本——仅错误
		// 分支消费（成功路径零新增分配）。
		code, respBody, handled, callErr = callUpstream(caller, ctx, w, r, reqID, groupID, start, sel, cred, body, st.stream, st.delivery)
	}
	// code==0 && callErr != nil 的网络错误分类（Warn）在循环内完成；本 attempt
	// 只代发 Warn（文案 chat 版）。ctx.Err()==nil 判定与循环 499 分支同序
	// （客户端断连不 Warn）。
	if code == 0 && callErr != nil && ctx.Err() == nil {
		// Warn 留痕：错误文本全量、request_id/account_id/model 字段。
		a.p.log.Warn("upstream connection failure",
			logx.String("request_id", reqID),
			logx.Int64("account_id", sel.AccountID),
			logx.String("model", sel.Model),
			logx.String("error", redactPatchKey(callErr.Error(), upstreamKeyOf(sel))))
	}
	return code, respBody, nil, handled, callErr
}

// precheckPrice 按组、已决议档位与本格式的用量边界预检。仅 search 有按次缺价兜底。
func (p *Proxy) precheckPrice(format domain.RequestFormat, groupID int64, model, tier string) error {
	if p.bill == nil || p.bill.Resolver == nil {
		return nil
	}
	switch p.bill.Resolver.PrecheckPricesForGroup(groupID, model, tier, time.Now(), format) {
	case domain.PriceOverflow:
		return errPriceOverflow
	case domain.PriceMissing:
		if format != domain.FormatOpenAISearch {
			return errNoPrice
		}
	}
	return nil
}

// imagesCallerFor 按端点路径选 images 调用器（generations/edits 上游子路径
// 不同；两端点同一格式 openai-images——路径后缀区分，New 构造的调用器复用，
// per-request 零分配）。
func (p *Proxy) imagesCallerFor(r *http.Request) UpstreamCaller {
	if strings.HasSuffix(r.URL.Path, "/edits") {
		return p.imageEdits
	}
	return p.imageGenerations
}

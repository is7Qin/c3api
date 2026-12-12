// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/pkg/logx"
)

// errCodexSearchNotIntegrated 501：codex 适配层未装配（SetCodex 未调用——main
// 装配缺失的显式拒绝，不让凭据缺失路径误报 502/network；与 images/resp 路径
// 同款）。
var errCodexSearchNotIntegrated = &formatError{status: http.StatusNotImplemented, msg: "codex search unavailable (adapter not wired)"}

func searchDispatchBase(sel *api.Selection, reqModel, reqID string, start time.Time) AttemptOutcome {
	fp := "fp1"
	if sel != nil && sel.CandidateFingerprint != "" {
		fp = sel.CandidateFingerprint
	}
	mapped := ""
	accID := int64(0)
	tplID := int64(0)
	if sel != nil {
		mapped = sel.Model
		accID = sel.AccountID
		tplID = sel.TemplateID
	}
	return buildOutcome(CallerSearch, OperationTag(domain.OpSearch), outcomeParams{
		reqID:          AttemptID(reqID),
		routeClassID:   RouteClassID("rc1"),
		qualityClassID: QualityClassID("qc1"),
		fingerprint:    CandidateFingerprint(fp),
		templateID:     tplID,
		accountID:      accID,
		requestedModel: reqModel,
		mappedModel:    mapped,
		timing:         AttemptTiming{LatencyMS: max(time.Since(start).Milliseconds(), 0)},
		usage:          AttemptUsage{CallCount: 0},
	})
}

func emitSearchOutcome(ctx context.Context, p *Proxy, sel *api.Selection, o AttemptOutcome, healthKind rule.Kind, healthMsg string) {
	if sel == nil {
		return
	}
	if err := o.Validate(); err != nil {
		// 早退照样 return（控制流不变），但**不得静默**：本出口与 codex 出口
		// （emitCodexOutcome）同形——不经观测器、自己先 Validate，失败即丢；
		// 痕迹同样走 noteObservationRejected，否则「计数 = 观测面拒收总数」在这里
		// 又开一个口子（ObservationRejected 恒 0 的同类承诺）。
		p.noteObservationRejected(o, err)
		return
	}
	var health *AttemptHealthEvent
	if healthKind != 0 || healthMsg != "" {
		health = &AttemptHealthEvent{Kind: healthKind, ErrorMessage: healthMsg}
	}
	if o.Result == ResultClientCancel {
		health = nil
	}
	p.observeDispatchOutcome(ctx, o, health)
}

// HandleSearch 转发 codex /v1/alpha/search：codex CLI 以
// 独立 unary POST 调 web search（模型发 web.run tool call 时触发，与主
// /responses 流并发）。透传语义：请求体/响应体原样（opaque results/
// encrypted_output 网关零解析——alpha 端点实验性，上游变更网关免疫）。
//
// 与主 handleFormat 的差异（search 专属语义）：
//   - 账号选择：body.model → selectWithPlan(groupID, openai-responses, model,
//     ApplyModelMapping=false)（复用主流 resp 路由面——四类型全可达；独立选号
//     无会话绑定：search 请求自包含，上游鉴权 = 有效 Bearer，无会话亲和机制）
//   - 不走计费预检（余额/缺价 402 均不执行——search 无预检语义；按次价在
//     2xx 落账时结算，零余额透支扣费为产品语义）
//   - 四类型分派：codex-oauth/codex-pat → codex-sdk
//     Search（适配层 clientFor 缓存客户端直接复用；固定 SDK 官方端点 https://chatgpt.com/backend-api/codex/alpha/search，网关零拼装，
//     test transport 仅 host 重写保留官方 path；Auth 注入/刷新/fatal 生命周期
//     复用既有 SDK 面）；api_key/responses-special → 静态透传（Bearer upstream
//     key 直连上游；URL 裸根派生
//     base/v1/alpha/search，固定 /v1/alpha/search）。组内混合类型路由允许
//   - x-codex-turn-metadata：静态路径如实透传，SDK 路径不转发——静态
//     rawPostCT 现收 r.Header 过 RelayHeaders，该键不在全仓唯一清单 relayDeny
//     ⇒ 客户端带就发（与主流静态路径同源）；SDK 路径结构上不采客户端头
//   - 不做 ModelMapping 改写：请求体原样 = 映射对 search
//     不生效（上游收客户端模型名）——零解析是显式约束
//   - 计费：2xx → usage_logs 行（format=openai-search + call_count=1 +
//     price_per_call_millis=PriceResolver call 档（codex-search 模型） + cost=按次价×整单
//     倍率）；非 2xx/网络错误 → 不计费
//
// 复用面：guardPipeline（鉴权/配额/并发门禁/限流序列）、
// selectWithPlan + handleSelectError、信封分类（statusOf/upstreamBody）、
// failoverLoopWithPlan
// （每轮按当轮 sel.CredentialType 重新分派——跨类型换账号复用旧调用器会把健康账号路由到错误凭据路径）、
// recordRejected/finish/buildLog/MarkResult 全部既有机制。
func (p *Proxy) HandleSearch(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := newReqID()
	r, rm, level, ok := p.guardPipeline(w, r, domain.FormatOpenAISearch, reqID, start, false)
	if !ok {
		return
	}
	// 门禁释放：先释并发门禁后减 inflight（与现状 defer LIFO 同序）。
	defer p.inflight.Add(-1)
	defer p.auth.Release(rm.meta, level)
	groupID := rm.meta.GroupID

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, p.cfg.MaxBodySize))
	if err != nil {
		writeErr(w, errBody)
		return
	}
	// 本地 400（同 handleFormat 语义：json.Valid 硬门零分配；search 无 stream/
	// service_tier 面——body 原样透传，不做任何改写）。
	if !json.Valid(body) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "invalid request body: invalid JSON"}})
		return
	}
	// 客户端请求模型（日志口径 + 选号）：gjson 顶层提取（1 次分配，与 resp
	// 流式路径同款）。model 缺失/非法 → 空串回落默认桶
	reqModel := gjson.GetBytes(body, "model").String()

	// 选号：复用主流 resp 路由面（openai-responses 格式——四类型全可达；
	// search 无独立路由，独立选号无会话绑定）。
	identity := api.AttemptPlanIdentity{RequestID: reqID, UserID: rm.meta.UserID, ApplyModelMapping: false}
	sel, plan, attempt, err := p.selectWithPlan(groupID, domain.FormatOpenAIResponses, reqModel, identity)
	if err != nil {
		p.handleSelectError(w, err, domain.FormatOpenAISearch)
		p.recordRejected(r.Context(), reqID, groupID, 0, reqModel, "", domain.FormatOpenAISearch, statusFor(err), domain.ErrNoAccount, 0, usageTuple{}, start, selectErrorMessage(err))
		return
	}
	defer leaseGuard(sel)

	// failover 循环（共享骨架，见 pipeline.go）：precheck=false（search 无缺价
	// 预检）；尾部推进走同一 resp 路由计划（openai-responses 车道）；耗尽
	// Retry-After 分支由 httpSink 判 lastCode。
	p.failoverLoopWithPlan(w, r, domain.FormatOpenAISearch, reqID, groupID, start, reqModel, body, sel, plan, attempt,
		attemptState{}, p.searchAttempt, p.httpSink, false)
}

// searchAttempt HandleSearch 的 attempt 实现（单次 codex search 上游调用，非
// 流式 unary 透传；四类型分派；无状态单例）。按当轮 sel.CredentialType 路由——
//   - codex-oauth/codex-pat → callCodexSearch
//   - api_key/responses-special → callStaticSearch
//
// 分派每轮重新执行（跨类型换账号按新类型走新路径，不缓存调用
// 器）。差异段（循环不代发）：Warn 文案 "upstream search connection failure"
type searchAttempt struct{ p *Proxy }

func (a *searchAttempt) call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, body []byte, st attemptState) (int, []byte, http.Header, bool, error) {
	var (
		code     int
		respBody []byte
		handled  bool
		callErr  error
	)
	if credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
		code, respBody, handled, callErr = a.p.callCodexSearch(ctx, w, r, reqID, groupID, start, sel, reqModel, body)
	} else {
		code, respBody, handled, callErr = a.p.callStaticSearch(ctx, w, r, reqID, groupID, start, sel, reqModel, body)
	}
	if code == 0 && callErr != nil && ctx.Err() == nil {
		// Warn 留痕（连接级/凭据错全文——Warn 不截断；循环不代发）。ctx 已取
		// 消（499 分支）不 Warn
		a.p.log.Warn("upstream search connection failure",
			logx.String("request_id", reqID),
			logx.Int64("account_id", sel.AccountID),
			logx.String("model", sel.Model),
			logx.Error(callErr))
	}
	return code, respBody, nil, handled, callErr
}

// callCodexSearch codex-oauth/codex-pat 类型 search 调用（SDK 路径）：凭据线
// 快照派生直供适配层→ 适配层 Search（clientFor 缓存客户端 → e.client.Search——body
// 零改写、响应零解析）→ 2xx → 响应原样写出 + MarkResult + finish
// （usageTuple{calls:1} 落 CallCount——按次计费在 applyBilling 的 search 分支
// 结算）；非 2xx → 信封分类返回（4xx 透传 / 429/5xx failover）。
//
//   - 适配层未装配（SetCodex nil）→ 501 显式拒绝（release + recordRejected +
//     writeErr，handled=true）
//   - 配置损坏（codex 账号缺 account_ext 快照）→ 连接级错误转移（handled=false
//     ——失败文本落盘，耗尽 502；不上报失效）
func (p *Proxy) callCodexSearch(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, body []byte) (int, []byte, bool, error) {
	if p.codex == nil {
		// 适配层未装配（SetCodex 未调用）：显式 501（防 nil 误走凭据缺失 502）。
		o := mergeDispatchBase(ctx, searchDispatchBase(sel, reqModel, reqID, start))
		o.Result = ResultFailed
		o.HTTPStatus = AttemptStatus(http.StatusNotImplemented)
		o.Commit = CommitUpstreamResponded
		o.Terminal = true
		o.BusinessFrameSent = false
		o.Usage = AttemptUsage{CallCount: 0}
		emitSearchOutcome(ctx, p, sel, o, rule.Kind5xx, errCodexSearchNotIntegrated.msg)
		sel.HandleOrDetached().Release()
		p.recordRejected(r.Context(), reqID, groupID, sel.AccountID, reqModel, mappedFor(reqModel, sel.Model), domain.FormatOpenAISearch, http.StatusNotImplemented, domain.ErrBilling, 0, usageTuple{}, start, errCodexSearchNotIntegrated.msg)
		writeErr(w, errCodexSearchNotIntegrated)
		return 0, nil, true, nil
	}
	if sel.Ext == nil {
		// 配置损坏（codex 账号必有 ext 行——快照缺 account_ext 行）：本地配置
		// 错误按连接级错误转移（失败文本落盘，耗尽 502 语义）；不上报失效
		return 0, nil, false, errCodexExtMissing
	}
	// 凭据线：快照派生直供适配层。Codex 端点固定 SDK 官方
	// https://chatgpt.com/backend-api/codex/alpha/search，网关零拼装。
	cred := sel.HandleOrDetached().Credential()
	// 非流式超时：TCP 黑洞读停滞 → 超时触发 → 连接级错误转移
	ctx, cancel := context.WithTimeoutCause(ctx, p.cfg.UpstreamTimeout, errGatewayUpstreamTimeout)
	defer cancel()
	// SDK 路径结构上不采客户端头：x-codex-turn-metadata 到此不转发（静态路径
	// 走 RelayHeaders，该键如实透传——见 callStaticSearch）
	resp, err := p.codex.Search(ctx, &cred, sel.Egress, body)
	if err != nil {
		if r.Context().Err() != nil {
			return 0, nil, false, r.Context().Err()
		}
		// 网关预算到期（WithTimeoutCause 的哨兵）给错误打标记：pipeline 的零状态
		// 归类据此判成 timeout（§3.1），客户端自己的 deadline 不会带这个标记。
		return statusOf(err), upstreamBody(err), false, markGatewayBudget(ctx, err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp.Raw)
	// 2xx → 按次计费落账（call_count=1）
	o := mergeDispatchBase(ctx, searchDispatchBase(sel, reqModel, reqID, start))
	o.Result = ResultSuccess
	o.HTTPStatus = AttemptStatus(http.StatusOK)
	o.Commit = CommitResponseStarted
	o.BusinessFrameSent = true
	o.Terminal = true
	o.Usage = AttemptUsage{CallCount: 1}
	emitSearchOutcome(ctx, p, sel, o, rule.KindOK, "")
	p.finish(sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, mappedFor(reqModel, sel.Model), domain.FormatOpenAISearch, http.StatusOK, domain.ErrNone, usageTuple{calls: 1}, start)), CommitResponseStarted))
	return http.StatusOK, nil, true, nil
}

// callStaticSearch api_key/responses-special 类型 search 调用（静态透传路径）：
// 既有静态 key 通道（credentialFor → aiclient rawPost——Bearer upstream key
// 直连上游；URL 裸根派生 base/v1/alpha/search——与主流静态 responses 路径
// base/v1/responses 同款派生语义，尾段即 /alpha/search）。错误信封 = 原始
// HTTP 状态 + body 透传
//
// 客户端头如实透传（x-codex-turn-metadata 不在 relayDeny ⇒ 客户端带就发；
// 仍不转发的那条只剩上面的 SDK 路径）
func (p *Proxy) callStaticSearch(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, body []byte) (int, []byte, bool, error) {
	cred, err := p.credentialFor(sel)
	if err != nil {
		return 0, nil, false, err
	}
	// 非流式超时：TCP 黑洞读停滞 → 超时触发 → 连接级错误
	// 转移
	ctx, cancel := context.WithTimeoutCause(ctx, p.cfg.UpstreamTimeout, errGatewayUpstreamTimeout)
	defer cancel()
	// request_patch（spec §3 矩阵：search 面头 + body）：search body 是 JSON
	// 合成体，照常 splice；键 = openai-search。
	body = p.bodyPatch(sel, patchKeySearch, body)
	resp, err := p.clients.SearchRaw(ctx, sel.TemplateID, sel.BaseURL, targetPath(sel, pathKeySearch, defaultPathSearch), cred, body, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKeySearch, cred))
	if err != nil {
		if r.Context().Err() != nil {
			return 0, nil, false, r.Context().Err()
		}
		// 网关预算到期（WithTimeoutCause 的哨兵）给错误打标记：pipeline 的零状态
		// 归类据此判成 timeout（§3.1），客户端自己的 deadline 不会带这个标记。
		return statusOf(err), upstreamBody(err), false, markGatewayBudget(ctx, err)
	}
	if resp.StatusCode != http.StatusOK {
		rb := readUpstreamBody(resp)
		resp.Body.Close()
		return resp.StatusCode, rb, false, nil
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return 0, nil, false, err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	// 2xx → 按次计费落账（call_count=1）
	o := mergeDispatchBase(ctx, searchDispatchBase(sel, reqModel, reqID, start))
	o.Result = ResultSuccess
	o.HTTPStatus = AttemptStatus(http.StatusOK)
	o.Commit = CommitResponseStarted
	o.BusinessFrameSent = true
	o.Terminal = true
	o.Usage = AttemptUsage{CallCount: 1}
	emitSearchOutcome(ctx, p, sel, o, rule.KindOK, "")
	p.finish(sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, mappedFor(reqModel, sel.Model), domain.FormatOpenAISearch, http.StatusOK, domain.ErrNone, usageTuple{calls: 1}, start)), CommitResponseStarted))
	return http.StatusOK, nil, true, nil
}

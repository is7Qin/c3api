// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// geminiNativeCaller 是 gemini **原生直通**的 UpstreamCaller（spec
// gemini-native-passthrough §5.1 S1）：客户端说 Gemini 原生协议 + 组里有可用
// gemini 模板 ⇒ 零转换直通，不经过 internal/protoconv。
//
// 与 convertedCaller 的分工（**不要合并**）：
//   - 本文件只做「读后（已由 readGeminiFormatBody 完成）→ 出网 → 原样写出 →
//     用量/日志/失败分类」，复用既有唯一实现；
//   - 三条既有唯一实现的复用点（禁在这里复制）：
//     1. 请求体后处理 `readGeminiFormatBody`（模型 URL 注入 + 重复顶层键硬门）；
//     2. 出网面 `geminiUpstreamPath` / `stripGeminiEnvelope` / `x-goog-api-key`
//     （与 T3 的三个 gemini 上游方向同一份）；
//     3. 用量 `geminiUsage`（唯一提取实现；净额 `prompt-cached`、输出含 thoughts）、
//     帧编码 `geminiFrameWriter`（两种编码的唯一写出点）、错误帧
//     `geminiWriteStreamError`。
//
// 车道优先级沿用既有语义（`caller.go` 直连优先、`convertedRoute` 只补差）：
// 本调用器注册进 `p.callers[domain.FormatGemini]` 就有资格被选中，**不新增第二套
// 优先级判定**。车道差异只经 debug 字段 `gemini_lane` 表达（`gemini.go` 的
// `geminiLane` 是唯一格式化点，spec §5.2）。
type geminiNativeCaller struct{ p *Proxy }

func (c *geminiNativeCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	p := c.p
	// 车道可观测（spec §5.2）：唯一格式化函数 + 每个调用器各调用一次。
	// 只记动作词与车道，不记模型/凭据（凭据永不出日志）。
	// 热路径纪律：字段只在 debug 生效时构造（`DebugEnabled()` 先判，info 档
	// 下连 `logx.String` 的调用与字符串都不产生）。
	if p.log.DebugEnabled() {
		p.log.Debug("gemini native call",
			logx.String("gemini_lane", geminiLane(true)),
			logx.String("gemini_action", geminiAction(stream)))
	}
	// 客户端请求模型：URL 的 `{model}` 已由 readGeminiFormatBody 注入 body（单键）。
	reqModel := gjson.GetBytes(body, "model").String()

	if stream {
		ctx, cancel := context.WithTimeoutCause(ctx, p.cfg.UpstreamStreamTimeout, errGatewayUpstreamTimeout)
		defer cancel()
		// 出网顺序与 T3 的三个 gemini 上游方向逐条一致：bodyPatch → 剥离 → 出栈。
		// 模型在 URL、流式在 URL 动作 ⇒ 出网体不得带 model/stream（A1/A5）。
		streamBody := stripGeminiEnvelope(p.bodyPatch(sel, patchKeyGemini, body))
		// 上游恒 `alt=sse`：客户端编码（`data:` 行 vs JSON 数组）与上游无关，
		// 由 geminiFrameWriter 唯一决定（spec §5.1.4）。
		resp, err := p.clients.RawPost(ctx, sel.TemplateID, sel.BaseURL,
			geminiUpstreamPath(sel.CredentialType, sel.Upstream, sel.Model, true),
			"x-goog-api-key", cred, streamBody, r.Header, sel.Egress.HTTP(),
			headerDecorator(sel, patchKeyGemini, cred))
		if err != nil {
			return statusOf(err), upstreamBody(err), false, err
		}
		if resp.StatusCode != http.StatusOK {
			rb := readUpstreamBody(resp)
			resp.Body.Close()
			// 2xx-非-200 归一 502 再交 pipeline（attempt_outcome 拒绝 ResultFailed+2xx）。
			return streamUpstreamStatus(resp.StatusCode), rb, false, nil
		}
		gw := geminiFrameWriter{array: !geminiAltSSE(r)}
		if gw.array {
			w.Header().Set("Content-Type", "application/json")
		} else {
			writeSSEHeaders(w)
		}
		// 数组模式必须关通用保活（`: keepalive` 会破坏 JSON），与转换车道的
		// `geminiStreamInterval` 同一决议函数。
		out := sserelay.NewOutput(w, geminiStreamInterval(p.cfg.StreamKeepaliveInterval, gw.array),
			sserelay.OutputOptions{Ctx: ctx, Cancel: cancel})
		defer out.Release()
		// gemini 的 usageMetadata 是**累计值快照**：逐字段 presence 覆盖（T3-0
		// 冻结口径），缺失键保持——不能用"对象存在"当开关。
		var gusage geminiUsageFields
		// TTFT（首 token 毫秒）：首个 SSE 帧到达时间，写出前 seam 记录。
		var ttft *int64
		err = sserelay.Relay(ctx, w, resp.Body, sserelay.Config{
			Output: out,
			// 流内错误载荷 = 本流失败（与其余车道同一判据：gemini 错误信封是
			// `{"error":{…}}`，命中即停流，不当作普通帧转发）。
			FailOnErrorPayload: true,
			// **不传 cfg.Terminal**（spec A4）：原生路径不合成任何终态帧。终态
			// 就是上游 EOF；数组模式的收尾 `]` 是**帧外框**，见下方显式补写。
			// Mapper 是恒等的——payload 字节原样交给 geminiFrameWriter 编码
			// （不改写 modelVersion：直通=字节级，A1/A2/A4）。
			Mapper: func(ev sserelay.Event) ([]byte, bool) { return gw.frame(ev.Data), false },
			OnEvent: func(ev sserelay.Event) {
				if ttft == nil {
					ms := time.Since(start).Milliseconds()
					ttft = &ms
				}
				gusage.merge(geminiUsage(ev.Data))
			},
		})
		resp.Body.Close()
		if err == nil {
			// 干净 EOF：数组模式的 `]` 与首 `[`、帧间 `,` 同层，是**帧外框**而不是
			// 终态帧。没有 Terminal 钩子之后这一步归调用器自己补（spec §5.1.5 /
			// 评审 R1）。`closeArrayIfNeeded` 自带写 + flush，并以 `g.open` 为门 ⇒
			// 零帧流不产孤立括号；`closed` 位保证与错误出口不会各写一次。
			gw.closeArrayIfNeeded(out)
		}
		it, ot, cr := gusage.tuple()
		// gemini 上游没有缓存写（cc）/宿主工具（calls/tools）信号：显式零值。
		u := usageTuple{it: it, ot: ot, cr: cr, cc: 0, cc1h: 0, calls: 0, tools: domain.ToolCallCounts{}}
		usage := AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr}
		if ttft != nil {
			ctx = context.WithValue(ctx, ctxKeyTTFT{}, ttft)
		}
		base := mergeDispatchBase(ctx, geminiNativeBaseOutcome(groupID, sel, reqID, reqModel, start))
		if err != nil {
			// 统一出口判定（§3.7）：取消/写失败不补写；未提交交 pipeline；已提交
			// 写客户端协议的 error 帧。**不新造退出判定**，与 chat 原生车道同源。
			exit := classifyStreamExit(ctx, out, err, usage, ttft)
			if exit == streamExitUncommitted {
				// 未提交读取失败 → pipeline（handled=false，可 failover/写 JSON）；
				// 网关预算到期（零帧）给错误打标记：pipeline 归类成 timeout（§3.1）。
				return statusOf(err), nil, false, markGatewayBudget(ctx, err)
			}
			// 已提交 / 写失败：唯一归因只在这里算一次（§3 序 0a–0c + 1–5）。
			f := streamFailureOf(ctx, exit, err)
			// 交付事实快照（必须在补写错误帧之前）：补写失败会把 WriteFailed
			// 由 false 翻成 true，晚读会让同一次故障的取值漂移。
			framesSent, writeFailed := out.BusinessFrameSent(), out.WriteFailed()
			if exit != streamExitClientCancel && out.Committed() {
				// gemini 客户端的错误帧**必须**经 gw 编码（数组模式还要闭合 `]`）：
				// 唯一写出点是 geminiWriteStreamError，不是 writeClientStreamError。
				geminiWriteStreamError(out, &gw, streamErrMessage(err), geminiErrorStatus(f))
			}
			// 中止/失败都保留已采集的 usage/TTFT（成功请求丢日志防线）。
			outcome := chatOutcomeForAbort(base, framesSent, u, ttft, exit == streamExitClientCancel)
			p.reportGeminiOutcome(ctx, outcome, sel, reqID, groupID, reqModel, start, f,
				commitStateFor(framesSent, writeFailed, clientEnded(exit, f)))
			return 0, nil, true, nil
		}
		// 流式成功：TTFT + 已聚合 usage 经 typed outcome 统一记录（恰一次）。
		outcome := chatOutcomeForSuccess(base, ttft, u)
		p.reportGeminiOutcome(ctx, outcome, sel, reqID, groupID, reqModel, start, streamFailure{}, outcome.Commit)
		return 200, nil, true, nil
	}

	// 非流式：唯一的非流出栈 `p.rawJSON`（保住 UpstreamTimeout 与
	// markGatewayBudget 归类，spec §5.1.2）。出网顺序同上：bodyPatch → 剥离 → 出栈。
	upBody := stripGeminiEnvelope(p.bodyPatch(sel, patchKeyGemini, body))
	data, code, errBody, err := p.rawJSON(ctx, sel,
		geminiUpstreamPath(sel.CredentialType, sel.Upstream, sel.Model, false),
		"x-goog-api-key", cred, upBody, r.Header, headerDecorator(sel, patchKeyGemini, cred))
	if err != nil {
		return statusOf(err), nil, false, err
	}
	if code != 0 {
		return code, errBody, false, nil
	}
	// 上游字节**原样写出**：不重新序列化、不改写 modelVersion（A1 的字节级直通）。
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	// 非流式：一个体就是全部用量（缺失/非 JSON ⇒ 全 0，spec §5.6）。
	it, ot, cr := geminiUsage(data).tuple()
	u := usageTuple{it: it, ot: ot, cr: cr, cc: 0, cc1h: 0, calls: 0, tools: domain.ToolCallCounts{}}
	base := mergeDispatchBase(ctx, geminiNativeBaseOutcome(groupID, sel, reqID, reqModel, start))
	outcome := chatOutcomeForSuccess(base, nil, u)
	p.reportGeminiOutcome(ctx, outcome, sel, reqID, groupID, reqModel, start, streamFailure{}, outcome.Commit)
	return 200, nil, true, nil
}

// geminiNativeBaseOutcome 原生直通车道的派发身份骨架（三条出口共用一份投影）。
//
// RouteClassID / QualityClassID / Fingerprint / CallerCategory 与**计划规范身份**
// 同源：`formatSpecs` 把 FormatGemini 映射到 `callerKind=converted` +
// `op=gemini_generate`，spec §5.2 冻结「不加新 CallerCategory」，所以直通车道
// 记录的就是编译期已有的那一类——车道差异只经日志字段 `gemini_lane` 表达。
// 生产路径上 `mergeDispatchBase` 会用 plan-canonical 的
// RouteClassID/QualityClassID/Fingerprint/Ordinal/Lane/Generation 覆盖本函数的
// 投影值；这里的值只在「无 owner 观测」的直接调用（单测）里可见，与
// `anthropicBaseOutcome` 的写法同款（route/quality 走 domain 唯一构造函数）。
func geminiNativeBaseOutcome(groupID int64, sel *api.Selection, reqID, reqModel string, start time.Time) AttemptOutcome {
	routeID, _ := domain.RouteClassID(groupID, domain.FormatGemini, reqModel, domain.OpGeminiGenerate)
	qualityID, _ := domain.QualityClassID(domain.CallerConverted, domain.FormatGemini, sel.Model, domain.OpGeminiGenerate)
	fp := sel.CandidateFingerprint
	if fp == "" {
		fp = hex.EncodeToString(routeID[:8])
	}
	return buildOutcome(CallerConverted, OperationTag(domain.OpGeminiGenerate), outcomeParams{
		reqID:          AttemptID(reqID),
		routeClassID:   RouteClassID(hex.EncodeToString(routeID[:])),
		qualityClassID: QualityClassID(hex.EncodeToString(qualityID[:])),
		fingerprint:    CandidateFingerprint(fp),
		templateID:     sel.TemplateID,
		accountID:      sel.AccountID,
		requestedModel: reqModel,
		mappedModel:    sel.Model,
		timing:         AttemptTiming{LatencyMS: max(time.Since(start).Milliseconds(), 0)},
	})
}

// reportGeminiOutcome gemini 客户端面的**唯一**记录点（三条出口都走这里：
// 流式成功 / 流式中止或失败 / 非流式成功）——计费落账恰一次、释放租约恰一次。
//
// 记录体与 chat 车道**同一份**（`reportFormatOutcome`，形参 `format` 是唯一的
// 差异：gemini 客户端的 `usage_logs.format` 必须是 gemini）。归因/健康/commit
// 语义因此不可能在两条车道之间漂移。
//
// 用量维度：gemini 上游没有缓存写（cc/cc1h）与宿主工具（calls/tools）信号 ⇒
// 共用体写显式零值；`total_tokens` 仍由 `buildLog` 单一计算点合成。
func (p *Proxy) reportGeminiOutcome(ctx context.Context, outcome AttemptOutcome, sel *api.Selection, reqID string, groupID int64, reqModel string, start time.Time, f streamFailure, commit CommitState) {
	// 观测面不是请求成败的责任人（与 chat 同口径）：非法 outcome 不落行、
	// 不释放租约以外的控制流变化——lease 由 failover 循环的 leaseGuard 收口。
	_ = p.reportFormatOutcome(ctx, domain.FormatGemini, outcome, sel, reqID, groupID, reqModel, start, f, commit)
}

// --- S2：`:countTokens`（spec gemini-native-passthrough §5.3）---

// geminiCountTokensUnsupportedKey 固定字面 drop 键（spec §7）：只在 fail-closed
// 时计一次。**客户端字节不入键**（模型名/方向名/账号都不进）——键必须可聚合，
// 按客户端输入分桶的计数表是攻击面（无界键空间）。
//
// 为什么不在 `internal/protoconv` 的 DropCounts 里：那张表的键是三元组
// `<方向>|<面>|<字段>`（转换丢弃的归因面），本键是**端点能力边界**，没有方向也
// 没有面；而且 S2 的路径所有权禁止改 `internal/protoconv/**`（spec §10）。所以
// 它是 proxy 自己的进程级计数器。
//
// 先例 `convLocalRejects`（`codex_local_reject.go`）：它经
// `sdkbridge.ConversationWorker` 的 `LocalRejects` 选项进 `/ops/workers` 的
// `conv_local_rejects`。本键走**同一条**接线（`ConversationWorkerConfig.
// CountTokensUnsupported` → `conversationWorkerStats.CapCountTokensUnsupported`），
// 四个同步点：`internal/sdkbridge/book_worker.go`、组合根
// （`cmd/server/wiring_codex.go`）、`openapi/openapi.yaml` 的
// `WorkerStatus.stats` 注释、`web/src/locales/{en,zh}.ts` 的 `ops.stats.*`。
//
// 键名 = `cap_count_tokens_unsupported`（spec backlog-cleanup-2 §4 S2）：`cap_` 是
// 第三个语义前缀（能力边界拒绝）。`conv_` 与 `shape_` 都不对——fail-closed 判定在
// native 车道同样触发（模板是纯 native `SupportedFormats:[gemini]` 时就可能命中），
// 而 `conv_` 表示转换面本地拒绝。
//
// **日志面的值不同名**：debug 日志仍写 `gemini_drop=count_tokens_unsupported`
// （spec §4 S2 的兼容裁决：日志面与统计面是两套名字，别混）。
const geminiCountTokensUnsupportedKey = "cap_count_tokens_unsupported"

// geminiCountTokensDropValue 日志面 `gemini_drop` 的固定值（与统计键名**故意**不同：
// 日志面是既有排障口径，改名会破坏已有告警/检索；统计键名要服从 `/ops/workers` 的
// 前缀分区门）。
const geminiCountTokensDropValue = "count_tokens_unsupported"

// geminiCountTokensUnsupported `cap_count_tokens_unsupported` 的计数实现（键名是
// geminiCountTokensUnsupportedKey）。
var geminiCountTokensUnsupported atomic.Int64

// GeminiCountTokensUnsupported 返回进程内 `cap_count_tokens_unsupported` 的累计值
// （B-I4）：fail-closed 的次数读口，组合根把它作为
// `ConversationWorkerConfig.CountTokensUnsupported` 注入 → `/ops/workers` 的
// `stats.cap_count_tokens_unsupported`。
//
// 进程级、无标签、不回零：键是固定字面（客户端模型名/方向/账号都不进键），所以
// 它可聚合、无界键空间风险为零。
func GeminiCountTokensUnsupported() int64 { return geminiCountTokensUnsupported.Load() }

// geminiCountTokensUnsupportedMsg fail-closed 的固定文案（spec §5.3.3 逐字）：
// 不带模板/方向/账号任何内部信息（§6）。
const geminiCountTokensUnsupportedMsg = "countTokens is not supported for this protocol conversion"

// geminiCountTokensFailClosed `:countTokens` fail-closed 的**唯一出口**：两条入口
// （① 组里选不出 gemini 模板；② 选中模板展开不出 `{action}`，spec §14-E10）都只做
// 判定，事实面全部收在这里——计数恰一次 + **一行** debug 日志 + 固定 404 信封。
//
// 对称性是刻意的：两条入口对客户端是同一个事实，观测面也必须同形（否则入口①在
// 日志里完全隐形，排障时只能看到一个「不明 404」）。日志键与值域由 spec §14-E11
// 裁决：`gemini_drop ∈ {count_tokens_unsupported}`（固定字面、客户端字节不入键），
// 另带既有 `gemini_action`/`gemini_lane`。
func (p *Proxy) geminiCountTokensFailClosed(w http.ResponseWriter) {
	geminiCountTokensUnsupported.Add(1)
	p.log.Debug("gemini countTokens unsupported",
		logx.String("gemini_action", geminiActionCountTokens),
		logx.String("gemini_drop", geminiCountTokensDropValue),
		logx.String("gemini_lane", geminiLane(true)))
	writeGeminiEnvelope(w, http.StatusNotFound, geminiCountTokensUnsupportedMsg)
}

// errCountTokensUnsupported 「这个模板承载不了这个动作」的**可重试、零记录**信号
// （spec backlog-cleanup-2 §4 S1.5）：attempt 返回它时 `code` 恒 0 且不带任何上游
// 字节，骨架据此换下一跳；耗尽时改走 `geminiCountTokensFailClosed`（一次 404 +
// 计数恰 +1），**不**落 attempt_logs / err_logs。
//
// 为什么不是 `handled=true` 的终态（spec §9 裁决 7）：组里可以混装模板——首个账号
// 的 custom 模板把动作写死、第二个账号的模板带 `{action}`，真正的答案是**换一跳再
// 试**。终态会在下一跳本可成功时给出错误 404，等于把配置问题变成用户可见失败。
// 反过来也不能让它落进 5xx/0 分类：那会把「模板没有占位符」记成传输层断开，给
// **健康账号**打冷却（`zeroStatusFailureClass` → seed-network）。
var errCountTokensUnsupported = errors.New("count tokens unsupported by upstream template")

// geminiCountTokensAttempt `:countTokens` 的单跳尝试（实现 `upstreamAttempt` 的
// `call` 单方法；无状态单例）。把「逐跳重算 cred + 出网 + 结果交骨架」搬进 attempt：
//   - `p.credentialFor(sel)` 与 `p.rawJSON(...)` 都在 attempt 内 ⇒ `{api_key}` 的
//     headerDecorator 与凭据**每跳重算**（failover 换号换值，与其它格式同纪律）；
//   - 上游非 200 **不写出**，交给骨架分类：4xx 终止（sink 原文透传）、429/5xx
//     可重试（这一条就是 A1/A3/A4 的放大面：默认 3、上限 8 次上游调用）；
//   - 模板展开不出 `{action}` ⇒ 哨兵（上面那条）；
//   - 凭据面缺陷与传输层中断仍然是**终态**（见下方两处注释的理由）。
type geminiCountTokensAttempt struct{ p *Proxy }

func (a *geminiCountTokensAttempt) call(ctx context.Context, w http.ResponseWriter, r *http.Request, _ string, _ int64, _ time.Time, sel *api.Selection, _ string, body []byte, _ attemptState) (int, []byte, http.Header, bool, error) {
	// 模板级能力判定**逐跳**（spec §14-E10 + backlog-cleanup-2 §4 S1.5）：只能看
	// 当前这一跳选中的账号模板。custom 模板可以把动作写死
	// （`v1beta/models/{model}:generateContent`、或静态 `models/fixed:generateContent`），
	// 写面只校验字符集/长度、不校验占位符 ⇒ 不拦的话 countTokens 会被展开成**写死
	// 的动作**打到上游：客户端以为在计数、上游收到的是生成请求（比拒绝更坏）。
	if !domain.UpstreamPathExpandsAction(sel.CredentialType, sel.Upstream) {
		// 逐跳留一行痕迹（A/B 次要 2）：哨兵跳**不落** attempt_logs/err_logs、
		// 不加 `cap_count_tokens_unsupported`（那是「整个请求无跳可用」的计数），
		// 于是「某个模板扛不住这个动作、每请求烧一跳」在运维面完全不可见。日志是
		// 唯一观测点：字段沿用既有 gemini 面（`gemini_drop` 固定值），计数语义
		// 不变（仍只在 `geminiCountTokensFailClosed` +1）。
		if a.p.log.DebugEnabled() {
			a.p.log.Debug("gemini countTokens unsupported hop",
				logx.String("gemini_action", geminiActionCountTokens),
				logx.String("gemini_drop", geminiCountTokensDropValue),
				logx.String("gemini_lane", geminiLane(true)),
				// 归因只到**模板**（哪个模板承载不了这个动作）——与 body sjson
				// 残余失败的 WARN 同口径（`template_id` + 格式），不带账号/凭据。
				logx.Int64("template_id", sel.TemplateID))
		}
		return 0, nil, nil, false, errCountTokensUnsupported
	}
	cred, err := a.p.credentialFor(sel)
	if err != nil {
		// 凭据面缺陷（账号配置错）：固定 502 + 固定文案，不回上游/内部原文。
		//
		// **不**交给骨架分类：换号换不掉模板配置错，而 `code=0 + callErr` 在
		// 骨架里一律按 network 归类 ⇒ 给这个（本可能健康的）账号打冷却，客户端
		// 还会从固定文案变成传输层原文。也不复用 `handleSelectError`（B-M2：
		// 那个分类器的 default 分支给 429 + 「group not found」，状态与文案双错）。
		writeGeminiEnvelope(w, http.StatusBadGateway, "upstream credential unavailable")
		// 终态写出**必须**归还并发槽（A/B 阻塞 2）：首跳由 `handleGeminiCountTokens`
		// 的 `defer leaseGuard(sel)` 兜底，但第 ≥2 跳的 sel 是本 attempt 拿到的，
		// 骨架只在「可重试换号」与 panic 路径上释放——终态出口不释放就会每次
		// 「失败后换跳成功/终止」永久吃掉目标账号一个槽（烧满 MaxConcurrency
		// 即整组不可用，直到重启）。`Release` 幂等（CAS 一次），与 leaseGuard
		// 重复是 no-op。
		sel.HandleOrDetached().Release()
		return 0, nil, nil, true, nil
	}
	// 出网：唯一展开器的 countTokens 动作 + `x-goog-api-key` + 唯一非流出栈
	// `p.rawJSON`（保住 UpstreamTimeout 与预算归类，§5.3.2）。bodyPatch 与
	// headerDecorator 与三条既有 gemini 出站路径同序（模板级声明，无配置时零成本）。
	data, code, upstreamBody, err := a.p.rawJSON(ctx, sel,
		domain.ExpandUpstreamPathAction(sel.CredentialType, sel.Upstream, sel.Model, domain.UpstreamActionCountTokens),
		"x-goog-api-key", cred,
		a.p.bodyPatch(sel, patchKeyGemini, body), r.Header,
		headerDecorator(sel, patchKeyGemini, cred))
	if err != nil {
		// 传输层中断（rawJSON 已用 markGatewayBudget 打标记）：归一表与流内错误
		// **同一份**（`geminiTransportStatus`：预算到期 504、其余 502），code 不会是 0。
		//
		// **有意不 failover**（与 429/5xx 不同）：骨架的耗尽面只能给
		// `passthroughStatus(then, 0)` = 502，把「网关预算到期」的 504 丢掉是客户端
		// 可见的行为退步，而这两种状态码的区分正是 `geminiTransportStatus` 的唯一
		// 价值（B-M1 归一口径）。故保持终态写出、逐字节不变。
		status := geminiTransportStatus(errors.Is(err, errGatewayUpstreamTimeout))
		writeGeminiEnvelope(w, status, "upstream request failed")
		sel.HandleOrDetached().Release() // 终态出口归还并发槽（同上，幂等）
		return 0, nil, nil, true, nil
	}
	if code != 0 {
		// 上游非 200：**不写出**，交给骨架（4xx 终止 + 原文透传；429/5xx 可重试）。
		// `rawJSON` 对「2xx 但不是 200」的归一（502 + 空体）也落在这里 ⇒ 变成一次
		// 可重试的 5xx（spec backlog-cleanup-2 §4 S1 的已知行为增量，见实现报告）。
		return code, upstreamBody, nil, false, nil
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	// 成功出口同样归还并发槽（同上，幂等）：第 ≥2 跳成功时没人替它释放。
	sel.HandleOrDetached().Release()
	return 0, nil, nil, true, nil
}

// geminiCountTokensSink `:countTokens` 的 HTTP 收尾：**只**覆盖 4xx 透传
// （spec gemini-native-passthrough §5.3.4 / A2：客户端拿到的是真实 google 错误体，
// 不重写形状、不套信封），其余（耗尽、预检）内嵌 `httpSink` 的 `st.format=gemini`
// 语义 —— 于是耗尽面仍是 google 信封 + **上游状态码**（A3），而不是统一 502 文本。
//
// 为什么必须自建 sink（spec §9 裁决 2）：`httpSink.writeUpstreamRejection` 走
// `writePassthrough`，对 gemini 会写 `writeGeminiEnvelope(status, "upstream
// rejected request")`——把上游 google 错误体替换成固定文案，直接违反 `:273` 的
// 「上游错误体原样透传」契约。
type geminiCountTokensSink struct{ httpSink }

func (s *geminiCountTokensSink) writeUpstreamRejection(w http.ResponseWriter, _ attemptState, code int, body []byte) {
	// 原样透传的唯一实现：不重新序列化、不改写状态码（`applyPassthroughHeader`
	// 可能已按规则补 Retry-After——那是骨架的既有语义，与其它格式一致）。
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

// handleGeminiCountTokens `POST /v1beta/models/{model}:countTokens`（spec §5.3）。
//
// 与 `handleGemini`（generate/stream）的分工：**不走** `handleFormatWith` 编排
// ——那个编排要注入 body.model、要做转换兜底，而 countTokens 两者都不要：
//   - 不注入 model（模型只在 URL，`CountTokensRequest` 无该字段）；
//   - 不转换（转换车道无法忠实计数 ⇒ fail-closed，禁止本地估算造数，§2.2）。
//
// **failover 走共享骨架**（spec backlog-cleanup-2 §4 S1：与其它格式同级）：
// `failoverLoopWithPlan` + 自建 attempt/sink。三个与其它格式不同的例外——都写在这
// 两处的实现注释里：`precheck=false`（零用量 ⇒ 不做缺价预检）、「上游错误体原样
// 透传」（sink 只覆盖 writeUpstreamRejection）、能力边界跳可重试零记录（哨兵）。
//
// 但**准入面与转发请求完全一致**：`guardPipeline` 的鉴权/配额/余额/两级并发/
// 限流全过（它打真上游，不允许绕开准入成为免费滥用面，spec §5.3.2 `［v2］`）；
// 准入拒绝按既有 `recordRejected` 落 err_logs（§5.5 的例外，非本处代码）。
//
// **零 usage、零计费**：本函数不调 `buildLog`/`finish`/`reportGeminiOutcome`
// ——`CountTokensResponse` 没有 usageMetadata，任何一行 usage_logs 都只能是编造的
// 数字（§5.5）。
func (p *Proxy) handleGeminiCountTokens(w http.ResponseWriter, r *http.Request) {
	normalizeGeminiAuth(r)
	start := time.Now()
	reqID := newReqID()
	// 日志只加 gemini 面既有字段（spec §7）：动作词新值 + 车道恒 native（本端点
	// 没有转换车道）。热路径纪律：`DebugEnabled()` 先判，info 档下零字段构造。
	if p.log.DebugEnabled() {
		p.log.Debug("gemini request",
			logx.String("gemini_action", geminiActionCountTokens),
			logx.String("gemini_lane", geminiLane(true)))
	}
	r, rm, level, ok := p.guardPipeline(w, r, domain.FormatGemini, reqID, start, true)
	if !ok {
		return
	}
	// 门禁释放顺序与 handleFormatWith 逐条一致（先释并发门禁后减 inflight）。
	defer p.inflight.Add(-1)
	defer p.auth.Release(rm.meta, level)
	groupID := rm.meta.GroupID

	model := chi.URLParam(r, "model")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, p.cfg.MaxBodySize))
	if err != nil {
		// 保哨兵指针（errBodies 的预编码表按指针命中）：与 readAndParseFormatBody 同款。
		writeGatewayTypeError(w, domain.FormatGemini, errBody)
		return
	}
	body, ok = readGeminiCountTokensBody(body, model, w)
	if !ok {
		return
	}

	// 直连车道判定：能选出 gemini 模板账号 ⇒ 原生直通可用。**不**做 convertedRoute
	// 兜底——转换车道下方 fail-closed。
	sel, plan, attempt, err := p.selectWithPlan(groupID, domain.FormatGemini, model,
		api.AttemptPlanIdentity{RequestID: reqID, UserID: rm.meta.UserID, ApplyModelMapping: true})
	if err != nil {
		// 集中失败（spec §5.3.3）：组里配了 gemini_to_* 方向但选不出 gemini 模板
		// ⇒ 客户端本以为能计数，转换车道却无法忠实计数 ⇒ 固定 404 + 计数键 +
		// **零上游调用**（编数字比拒绝更坏）。
		//
		// 只认 ErrFormatUnavailable（"没有任何模板支持 gemini"）：方向存在但这
		// 一刻没有可用账号（ErrNoAvailable/ErrAttemptsExhausted）或计划未就绪是
		// **可重试的准入事实**，按既有 handleSelectError 回 429/503 —— 伪装成
		// 「协议不支持」会让客户端放弃一个本来正确的请求。
		if _, _, converted := convertedRoute(rm.meta.ProtocolConverts, domain.FormatGemini); converted &&
			errors.Is(err, api.ErrFormatUnavailable) {
			p.geminiCountTokensFailClosed(w) // 与哨兵耗尽**同一个出口**（计数 + 日志 + 信封）
			return
		}
		p.handleSelectError(w, err, domain.FormatGemini)
		return
	}
	// 租约释放走既有 leaseGuard（datapath 门禁的句柄/Release 计数因此不变——骨架
	// 每跳自己 Release，但**首个** sel 的 lease 已交给 leaseGuard，与其它格式入口
	// 同形：N>=1 时骨架不会重复释放本轮之外的句柄）。
	defer leaseGuard(sel)

	// failover 骨架（spec backlog-cleanup-2 §4 S1.2）：precheck=false ——
	// countTokens **零用量零计费**，缺价预检在这里只会把「模型没配价」变成一次
	// 与上游无关的 402（先例 `forward_search.go` 同款）。
	//
	// `attemptState` **必须**带 format：gemini 信封与 `writeGatewayTypeError`
	// 完全靠 `st.format` 分派（`errors_envelope.go:88-89`、`pipeline.go` 的 4xx
	// 分支）。照抄 search 的零值 `attemptState{}` 会让耗尽面退回 chat 形状
	// （`{"error":{"message","type"}}`）——search 能照抄是因为它的客户端面就是
	// OpenAI 形状，gemini 不是。
	p.failoverLoopWithPlan(w, r, domain.FormatGemini, reqID, groupID, start, model, body, sel, plan, attempt,
		attemptState{format: domain.FormatGemini}, &geminiCountTokensAttempt{p: p}, &geminiCountTokensSink{}, false)
}

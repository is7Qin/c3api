// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package proxy 是 AI 请求热路径：分组 key 鉴权 → 调度器选号 → SDK 转发 → 用量采集。
// 规格 §6/§9。不变量：热路径零 DB、零 per-request 锁。
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/quality"
	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/supplier"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/logx"
)

type Config struct {
	// Managed Files is opt-in. Both the logical route and dedicated template are required.
	FilesModel            string
	FilesTemplateID       int64
	MaxBodySize           int64
	UpstreamTimeout       time.Duration // codex 非流式上游超时（resp/images 各自包 ctx——HTTPClient.Timeout 不可用：流式/非流式四方法共享，覆盖整响应体读取会切断长流式 SSE）。同源同值 cfg.Proxy.UpstreamTimeout（aiclient.Config.UpstreamTimeout 管 typed 面）
	UpstreamStreamTimeout time.Duration // 流式 backstop（非流式超时在 aiclient.Config/cfg.Proxy.UpstreamTimeout）
	FailoverAttempts      int
	UsageCapture          bool
	BillingCapture        bool // 计费开关（config.Billing.Enabled 映射；余额预检门控 + billable 行 Billed 出生标记取反——单写点后不再路由分流）
	// BehindCDN 客户端 IP 识别开关（config.proxy.behind_cdn 映射；默认 true——
	// clientIP 提取门控：true 按序采信供应商头，false 完全不读直取 RemoteAddr）。
	// 部署前提见 config.go 注释与 clientip.go：源站只对 CDN/反代暴露时方可采信。
	BehindCDN bool
	// LowBalanceConcCap 低余额用户级并发上限（config.proxy.low_balance_max_concurrency
	// 映射；0 = 关闭该特性——guardPipeline 保持逐位等价现状）。
	LowBalanceConcCap int
	// LowBalanceConcThresholdMilli 触发阈值（单位；config.proxy.low_balance_threshold_usd
	// × MoneyUnitsPerUSD 取整）。余额快照存在且严格小于它时把用户级上限钳为 LowBalanceConcCap。
	LowBalanceConcThresholdMilli int64
	// StreamKeepaliveInterval 上游响应后的客户端保活间隔（config.proxy.stream_keepalive_interval
	// 映射；默认 10s，0 = 关闭通用定时心跳）。Gemini SSE 写 `\n\n`，JSON 数组不发心跳；
	// 其它 SSE 写 `: keepalive\n`（codex images 自身 SDK 保活不受影响）。
	StreamKeepaliveInterval time.Duration
	// 仅在总预算和等待位都为正时启用；亲和等待包含在总预算内。
	ConcurrencyWaitTimeout time.Duration
	AffinityWaitTimeout    time.Duration
	MaxWaiting             int
}

// streamBudgetFunc 是「流式上游预算 ctx」的构造缝（包内类型；nil = 生产默认）。
// 生产代码只经 (*Proxy).streamBudgetCtx 取预算 ctx，默认实现建在**出口自己持有
// 的那层 ctx** 上（cfg.UpstreamStreamTimeout + errGatewayUpstreamTimeout 哨兵）；
// 测试经 p.streamBudget 替换预算的来源（spec h7-budget-determinism §5.2.1/§5.2.2：
// 注入点必须与出口持有的 ctx 同层，否则写失败恢复路径的 o.cancel() 会与到期
// 争抢同一个 cause）。调用点由 stream_budget_call_sites_gate_test.go 的 AST 门钉住。
type streamBudgetFunc func(context.Context) (context.Context, context.CancelFunc)

type Proxy struct {
	cfg     Config
	sched   *scheduler.Scheduler
	rec     *usage.Recorder
	clients *aiclient.Factory
	auth    *Auth
	log     *logx.Logger
	bill    *BillingHooks // 计费钩子；nil = 计费全关
	risk    *risk.Engine
	// errlog 错误明细落盘 worker（分表设计；nil = 未装配——拒绝/异常路径只聚
	// 合统计不落 err_logs 明细，测试/未装配形态）。与计费 flusher 完全解耦。
	errlog *usage.ErrLogWorker
	// attemptLogs attempt_logs 投递面（spec 2026-11-18 retry-observability §3；
	// nil = 未装配——写点 no-op）。生产实现 = usage.AttemptLogWorker，经
	// SetAttemptLogs 在构造后回填（不改 New 的参数签名：那会污染几十个调用点）。
	// 与 errlog **不同源**：err_logs 记终态错误，本表记「每次失败 dispatch」，
	// 一次请求可以有 N 行。
	attemptLogs AttemptLogSink
	// qualityRecorder is wired by the quality pipeline.
	// Owned by main, reachable via composition; hot path not yet wired.
	qualityRecorder    *quality.Recorder
	pipelineFlowAppend AttemptFlowAppend
	// streamBudget 是流式预算 ctx 的测试缝（nil = 生产默认，见 streamBudgetCtx）。
	// 与 pipelineFlowAppend 同款：包内字段、构造期不赋值、测试按需覆盖；生产
	// 代码只在 streamBudgetCtx 里读它一次——不存在第二套预算来源。
	streamBudget streamBudgetFunc
	// cont is the hard-continuation binding store (internal/continuation,
	// main 经 Deps.Continuation 注入；nil = 未装配——Responses 请求零
	// Redis，previous_response_id 请求 fail-closed）。
	cont *continuation.Store
	// contBinder 是 REST 流式的异步绑定 worker（main 经 Deps.ContBind 注入）；
	// nil = 未装配——REST 流式绑定 no-op（测试友好）。字段名 contBinder 与同步方法
	// contBind 区分。
	contBinder *ContBindWorker
	inflight   atomic.Int64
	fileSpools atomic.Int32 // per-instance limit across keys, from upload read through dispatch
	// Capacity recovery must observe shutdown even when waiting is disabled.
	admissionStopped atomic.Bool
	waiting          *admission.Queue
	admission        admissionCounters
	// observationRejected 被观测面拒绝的终态尝试累计（Validate 拒收的非法
	// outcome，如零业务帧的 sent_ambiguous；只可能是编程错误）。进程内、自启动起。
	// 不导出、不设 public 访问器：唯一读者是同包的 DispatchObserverStats
	// （/api/admin/ops/workers）；它是 proxy 的内部不变量，不进 /healthz。
	observationRejected atomic.Int64
	callers             map[domain.RequestFormat]UpstreamCaller // 格式 → 上游调用器（New 构造，零查找 per-request 只一次 map 读）
	// imageGenerations/imageEdits images 端点调用器（同一格式
	// openai-images 两个端点，上游子路径不同——handleFormat 按请求路径选
	// 调用器，New 一次性构造免 per-request 分配）。
	imageGenerations *imagesCaller
	imageEdits       *imagesCaller
	// codexImagesGenerations/codexImagesEdits codex 类型 images 端点调用器
	//（§2：SDK GenerateImage 非流式；同一格式两端点——按请求路径选，
	// New 一次性构造免 per-request 分配）。
	codexImagesGenerations *codexImagesCaller
	codexImagesEdits       *codexImagesCaller
	// convCallers 协议转换路径调用器：方向 → convertedCaller（请求体已
	// 按方向转换，响应反向转换回客户端协议）。仅协议不匹配时才使用；off 组
	// 恒不触达（handleFormat 分支）。
	convCallers map[domain.ProtocolConvert]UpstreamCaller
	// codex SDK 适配层（§1——cred → Auth 缓存 / GenerateImage / 信封 /
	// fatal 统一回调全在适配层；main 经 Deps.Codex 注入，nil = 未装配 → codex
	// 类型 501 显式拒绝——防 nil 误走凭据缺失 502）。
	codex           *sdkbridge.Codex
	bps             *sdkbridge.BPS
	siwcEligibility *sdkbridge.SIWCEligibilityWorker
	// conversations Codex 会话簿（spec §5.3；main 经 Deps.Conversations 注入，恒非
	// nil）。nil 只出现在测试：选号时 Conversation 恒 false ⇒ 回到槽位路径，
	// 不会产出匿名身份。
	conversations *sdkbridge.Book
	// codexWSTransportWrap 测试 seam（生产恒 nil，只多一次指针比较）：包装 wsAttempt
	// codex 分支的上游传输。当前 SDK 在 Dial 阶段已按同一份首帧整形并拒绝，首帧
	// Send 不会再返回 ErrInvalidRequestBody；用例经它注入首帧失败，覆盖
	// wsAttempt.call → codexFirstFrameFailed 的调用点（C3-8 第 3 落点）。
	codexWSTransportWrap func(wsRelayTransport) wsRelayTransport
	// wsHeartbeatInterval resp-ws 心跳间隔 seam（测试缩短 200ms 验证心跳节
	// 奏；默认 responsesWSHeartbeatInterval——New 构造，生产路径不变）。
	wsHeartbeatInterval time.Duration
	wsConns             *wsRegistry
	// failover 骨架的单例 attempt/sink（管线骨架化）：无状态（per-request
	// 差异经 attemptState 按值流入——热路径零新增分配，同 callers map 惯例），
	// New 一次性构造。
	chatAttempt   upstreamAttempt
	searchAttempt upstreamAttempt
	wsAttempt     upstreamAttempt
	httpSink      pipelineSink
	wsSink        pipelineSink
	// supplier 供应商归属/分成率快照（spec 2026-10-09 §4.3；nil = 未装配/
	// 关闭态——热路径 stampSupplier 保持出生定态 credited=true，零 DB）。
	// main 经 SetSupplierSnapshot 注入，独立 ticker 刷新（§6.4）。
	supplier *supplier.SupplierSnapshot
}

// Deps New 的尾部一次性协作者（SetCodex / SetQualityRecorder /
// SetContinuationStore 三个事后回填折叠进构造，零语义变化——各字段 nil 语义
// 与原 setter 完全一致：Codex nil → codex 类型请求 501 显式拒绝；Recorder
// nil → 休眠依赖；Continuation nil → continuation 请求 fail-closed）。尾部
// struct 而非 3 个位置参数：New 本就 9 参，位置参数会冲到 12 个（>3 参
// smell），具名字段自文档且调用点可只填所需（Deps 同款）。
type Deps struct {
	// Codex codex SDK 适配层（nil = 未装配 → codex 类型请求 501）。
	Codex *sdkbridge.Codex
	// SIWCEligibility accepts independent reviews; nil disables submission.
	SIWCEligibility *sdkbridge.SIWCEligibilityWorker
	// BPS SDK adapter (nil = fail closed for BPS requests).
	BPS *sdkbridge.BPS
	// Recorder 质量记录器（休眠依赖；nil = 未装配）。
	Recorder *quality.Recorder
	// Continuation 硬续接绑定存储（nil = 未装配 → continuation 请求 fail-closed）。
	Continuation *continuation.Store
	// ContBind REST 流式异步绑定 worker（nil = 未装配 → REST 流式绑定 no-op，
	// 未装配形态零行为变化；与 Continuation 同处注入）。
	ContBind *ContBindWorker
	// Conversations Codex 会话簿（带对话标识的 Codex 请求由它合成身份，Redis 跨副本
	// 共享；main 恒构造）。nil 只出现在测试 → 带对话标识的请求也走槽位路径。
	Conversations *sdkbridge.Book
	Risk          *risk.Engine // nil disables session observation and billing changes.
}

// New 构造代理。bill 为计费钩子（nil = 计费全关——现有调用点/测试兼容）。
// errlog 为错误明细落盘 worker（分表设计；nil = 未装配——拒绝/异常路径只聚
// 统计不落 err_logs 明细）。deps 为尾部一次性协作者（零值 = 全部未装配，各
// nil 语义见 Deps）。
func New(cfg Config, sched *scheduler.Scheduler, rec *usage.Recorder, clients *aiclient.Factory, auth *Auth, log *logx.Logger, bill *BillingHooks, errlog *usage.ErrLogWorker, deps Deps) *Proxy {
	p := &Proxy{
		cfg: cfg, sched: sched, rec: rec, clients: clients, auth: auth,
		log: log, bill: bill, errlog: errlog, risk: deps.Risk,
		codex: deps.Codex, bps: deps.BPS, conversations: deps.Conversations, qualityRecorder: deps.Recorder, cont: deps.Continuation, contBinder: deps.ContBind,
		siwcEligibility:     deps.SIWCEligibility,
		wsHeartbeatInterval: responsesWSHeartbeatInterval,
		wsConns:             newWSRegistry(),
	}
	if cfg.ConcurrencyWaitTimeout > 0 && cfg.MaxWaiting > 0 {
		p.waiting = admission.New(cfg.MaxWaiting)
	}
	// 注册表：每格式一 caller，New 时一次性构造（per-request 零分配）。
	// 新格式（Gemini/Grok/ollama 等）= 1 个 caller 文件 + 此处一行注册。
	// images 格式两端点调用器分列（上游子路径不同），map 占位 + handleFormat
	// 按请求路径覆盖为具体调用器。
	p.callers = map[domain.RequestFormat]UpstreamCaller{
		domain.FormatOpenAIChat:      &chatCaller{p: p},
		domain.FormatOpenAIResponses: &responsesCaller{p: p},
		domain.FormatAnthropic:       &anthropicCaller{p: p},
		// gemini **原生直通**（spec gemini-native-passthrough §5.1 S1）：客户端说
		// Gemini 原生协议 + 组里有可用 gemini 模板 ⇒ 零转换直通（caller_gemini.go）。
		// 车道优先级仍是既有的「直连优先、`convertedRoute` 只补差」（caller.go），
		// 本行只是让 gemini 有了直连资格——**不新增第二套优先级**。
		domain.FormatGemini: &geminiNativeCaller{p: p},
	}
	p.imageGenerations = &imagesCaller{p: p, path: defaultPathImagesGen, op: domain.OpImagesGenerations}
	p.imageEdits = &imagesCaller{p: p, path: defaultPathImagesEdits, op: domain.OpImagesEdits}
	p.callers[domain.FormatOpenAIImages] = p.imageGenerations
	// 协议转换路径：每方向一 convertedCaller（构造期一次性建好；
	// 热路径分支只读 map，off 组不触达）。
	p.convCallers = map[domain.ProtocolConvert]UpstreamCaller{
		domain.ProtocolConvertChatToResp: &convertedCaller{p: p, dir: domain.ProtocolConvertChatToResp},
		domain.ProtocolConvertMessToResp: &convertedCaller{p: p, dir: domain.ProtocolConvertMessToResp},
		domain.ProtocolConvertRespToMess: &convertedCaller{p: p, dir: domain.ProtocolConvertRespToMess},
		domain.ProtocolConvertChatToMess: &convertedCaller{p: p, dir: domain.ProtocolConvertChatToMess},
		// 客户端 mess/resp → 上游 chat：目标协议是 FormatOpenAIChat，走
		// caller_converted 里新增的 chat 分支（ChatCompletionRaw / pathKeyChat /
		// chatUsageFromResponse）。门禁 TestConvCallersComplete 钉住
		// domain.AllProtocolConverts() 全覆盖。
		domain.ProtocolConvertMessToChat: &convertedCaller{p: p, dir: domain.ProtocolConvertMessToChat},
		domain.ProtocolConvertRespToChat: &convertedCaller{p: p, dir: domain.ProtocolConvertRespToChat},
		// 客户端 Gemini 原生 → 上游 chat（spec gemini-client-chat T1）：与上面
		// 两个方向共用同一个 convertedCaller（**不新写 geminiCaller**——选号/计费/
		// 日志/失败分类只允许一套编排）。
		domain.ProtocolConvertGeminiToChat: &convertedCaller{p: p, dir: domain.ProtocolConvertGeminiToChat},
		// 客户端 Gemini 原生 → 上游 Responses（spec gemini-to-resp T2a）：目标
		// FormatOpenAIResponses，convertedCaller 的默认（resp）分支覆盖它
		// （classifyResponsesFrame 分类，info.usageTerminal() 命中后由 responsesCompletedUsage 取值）。
		// 客户端 chat → 上游 gemini 原生（spec chat-to-gemini，全仓第 10 个方向；
		// gemini 首次作为**上游**）。目标 FormatGemini ⇒ 上游帧是 gemini 的完整
		// GenerateContentResponse，走 gemini 帧解码分支（不是 chat chunk 解析）。
		domain.ProtocolConvertChatToGemini: &convertedCaller{p: p, dir: domain.ProtocolConvertChatToGemini},
		domain.ProtocolConvertGeminiToResp: &convertedCaller{p: p, dir: domain.ProtocolConvertGeminiToResp},
		// 客户端 Gemini 原生 → 上游 Messages（spec gemini-to-mess T2b）：目标
		// FormatAnthropic，convertedCaller 的 anthropic 分支（AnthMessageRaw /
		// pathKeyAnthropic / scanAnthropicUsageFrame）覆盖它。
		domain.ProtocolConvertGeminiToMess: &convertedCaller{p: p, dir: domain.ProtocolConvertGeminiToMess},
		// resp / mess 客户端 → 上游 gemini 原生（spec resp-mess-to-gemini T3-1/T3-2）：
		// 目标 FormatGemini ⇒ 走 caller_converted 的 gemini 传输分支
		// （x-goog-api-key / alt=sse / 出网前剥离 model+stream / stripGeminiEnvelope），
		// 与 chat_to_gemini 同一套编排。
		domain.ProtocolConvertRespToGemini: &convertedCaller{p: p, dir: domain.ProtocolConvertRespToGemini},
		domain.ProtocolConvertMessToGemini: &convertedCaller{p: p, dir: domain.ProtocolConvertMessToGemini},
	}
	p.codexImagesGenerations = &codexImagesCaller{p: p}
	p.codexImagesEdits = &codexImagesCaller{p: p}
	// failover 骨架单例：attempt/sink 无状态（差异状态按值经 attemptState
	// 流入）——init 期一次性分配，per-request 零新增分配。
	p.chatAttempt = &chatAttempt{p: p}
	p.searchAttempt = &searchAttempt{p: p}
	p.wsAttempt = &wsAttempt{p: p}
	p.httpSink = &httpSink{}
	p.wsSink = &wsSink{}
	return p
}

// streamBudgetCtx 是流式上游预算 ctx 的**唯一**构造点（spec h7-budget-determinism
// §5.2.1）。默认实现与原先散在 8 个流式出口里的
// `context.WithTimeoutCause(ctx, p.cfg.UpstreamStreamTimeout, errGatewayUpstreamTimeout)`
// 逐字等价：到期用 errGatewayUpstreamTimeout 哨兵表达 cause（序 0b 归因只认它，
// 见 streamFailureOf），取消走标准 CancelFunc。
//
// 为什么必须收敛成一个方法：调用点下沉到「出口自己持有的那层 ctx」是 0b 出口的
// 结构性前提——预算 ctx 与交给 sserelay 的 Output 是同一个对象时，写失败恢复路径
// 的 o.cancel() 只可能再次触发同一次到期（幂等），不存在「谁先把 cause 改成
// Canceled」的空间。散写就退回「靠人记得改 8 处」，所以由
// stream_budget_call_sites_gate_test.go 的 AST 门机械钉住。
//
// 测试缝：p.streamBudget 非 nil 时**完全替换**预算来源（_test.go 用它把「到期」
// 从墙钟改成首帧写失败事件触发）。
func (p *Proxy) streamBudgetCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.streamBudget != nil {
		return p.streamBudget(ctx)
	}
	return context.WithTimeoutCause(ctx, p.cfg.UpstreamStreamTimeout, errGatewayUpstreamTimeout)
}

// QualityRecorder returns the dormant quality recorder (may be nil in tests).
func (p *Proxy) QualityRecorder() *quality.Recorder { return p.qualityRecorder }

func (p *Proxy) Inflight() int64 { return p.inflight.Load() }

// CloseAllWS force-closes hijacked connections after StopAdmission. Only
// queued upgrades may finish their rejection within the shutdown budget.
func (p *Proxy) CloseAllWS(ctx context.Context) {
	if p.wsConns != nil {
		p.wsConns.closeAll(ctx)
	}
}

// SetInstancesProvider 注入集群实例数 N 提供者（多实例预算分摊；discovery
// 构造后调用——main 装配点：px.SetInstancesProvider(disco)，spec
// 2026-08-25-redis-instance-discovery-design §2.2）。转发给 auth（gate 预算
// ceil(剩余/N)）；N 在每次预算分配现读，心跳计数变化 ≤1 tick 天然生效。
func (p *Proxy) SetInstancesProvider(inst InstancesProvider) {
	p.auth.SetInstancesProvider(inst)
}

// finish 先释放并发槽，再计价、扣配额和记录用量。start 始终是准入前的请求起点，
// 不随重试更新；ctx 和起点只同步借用，不写入待入队行。
func (p *Proxy) finish(ctx context.Context, start time.Time, sel *api.Selection, l *domain.UsageLog) {
	if sel != nil {
		sel.HandleOrDetached().Release()
	}
	p.recordAttemptLog(ctx, start, sel, l)
}

// recordAttemptLog 落账（计费 + 供应商盖章 + 入库），**不动并发槽**。
//
// 拆出来的唯一理由：账号级终止的失败行要落，但请求还要换号继续——槽必须由
// 故障转移循环在重试前统一释放（finish 会在这里就 Release，导致循环的
// "release exactly once before retry" 变成双释放）。
func (p *Proxy) recordAttemptLog(ctx context.Context, start time.Time, sel *api.Selection, l *domain.UsageLog) {
	if l != nil && logBillable(l) {
		p.applyBilling(ctx, l, start.UnixNano(), nil)
		if p.cfg.BillingCapture {
			delta := p.auth.DeductQuota(l.KeyID, l.Cost)
			if delta > 0 && p.rec != nil {
				p.rec.AddQuota(l.KeyID, delta)
			}
		}
	}
	if p.cfg.UsageCapture && l != nil {
		// 保留未走流失败或 failover 分类的入口的末端防线。
		l.ErrorMessage = redactLogKey(l.ErrorMessage, upstreamKeyOf(sel))
		// 供应商收益出生定态（spec 2026-10-09 §4.2）：归属/分成/credited 三列
		// 在计费完成后按**选中账号时捕获**的财务上下文盖章（关闭态 credited=true
		// 且零列——新行不入收益索引）。
		p.stampSupplier(sel, l)
		p.routeLog(l)
	}
}

// pricingPromptTokens 仅用于文本选档：净输入加缓存读写，1h 写已包含在总写入中。
func pricingPromptTokens(l *domain.UsageLog) int64 {
	in, read, write := max(l.InputTokens, 0), max(l.CacheReadTokens, 0), max(l.CacheCreationTokens, 0)
	if in > math.MaxInt64-read || in+read > math.MaxInt64-write {
		return math.MaxInt64
	}
	return in + read + write
}

// applyBilling 计费计算（统一 PriceEntry/variants 解析，零 DB）。
func (p *Proxy) applyBilling(ctx context.Context, l *domain.UsageLog, started int64, memo *risk.Identity) {
	if p.bill == nil || p.bill.Resolver == nil {
		return
	}
	if l.Format == domain.FormatOpenAIImages {
		p.applyImageBilling(l)
		return
	}
	if l.Format == domain.FormatOpenAISearch {
		p.applyFunctionBilling(l)
		return
	}
	model := l.MappedModel
	if model == "" {
		model = l.Model
	}
	if model == "" {
		return
	}
	rp, ok := p.bill.Resolver.ResolvePricesForGroup(l.GroupID, model, pricingPromptTokens(l), l.BillingTier, time.Now())
	if rp.Overflow {
		p.billingOverflow(l)
		return
	}
	if !ok {
		p.log.Warn("billing price lookup failed", logx.String("model", model))
		l.BillingTier = "no_price"
		return
	}
	// Tier selection uses gross prompt tokens, invariant under the split. Only
	// the billable row changes, before price snapshots, costs and quota.
	if l.CacheReadTokens > 0 && logBillable(l) && p.riskMatch(ctx, l.KeyID, started, memo) {
		if l.InputTokens > math.MaxInt64-l.CacheReadTokens {
			p.billingOverflow(l)
			return
		}
		l.InputTokens += l.CacheReadTokens
		l.CacheReadTokens = 0
	}
	if rp.InputPerM != nil {
		l.PriceInputMillis = rp.InputPerM
	}
	if rp.OutputPerM != nil {
		l.PriceOutputMillis = rp.OutputPerM
	}
	if l.CacheReadTokens > 0 && rp.CacheReadPerM != nil {
		l.PriceCacheReadMillis = rp.CacheReadPerM
	}
	// 缓存写按 TTL 拆 5m/1h（spec 2026-12-01-cache-ttl-billing R3.4/R3.5）：两
	// token 列先钳非负并保证 cc1h ≤ cc，成本走分价纯函数、快照走生效价 helper。
	cc := max(l.CacheCreationTokens, 0)
	cc1h := min(max(l.CacheCreation1hTokens, 0), cc)
	l.PriceCacheCreationMillis, l.PriceCacheCreation1hMillis = snapshotCacheWritePrices(rp, cc, cc1h)
	cost, ok := billing.CostFromResolvedCacheTTL(rp, l.InputTokens, l.OutputTokens, l.CacheReadTokens, cc-cc1h, cc1h)
	if !ok {
		p.billingOverflow(l)
		return
	}
	// 先模型、后工具。纯 token 行零额外查表。
	if l.ImageCalls > 0 || l.ToolCalls.Total() > 0 {
		component, ok := p.callComponent(l, rp.PricePerImage)
		if !ok || component > math.MaxInt64-cost {
			p.billingOverflow(l)
			return
		}
		cost += component
	}
	l.AboveHit = false
	p.applyMultiplierLog(l, cost)
}

// callComponent 文本车道的按单元成本与快照：图片按张、各工具按次。
// 单类直接别名单价；多类取加权均价；全无价为 NULL，显式免费为 0。
func (p *Proxy) callComponent(l *domain.UsageLog, imagePrice *int64) (int64, bool) {
	var sum domain.PriceSum
	var price *int64
	var units int64
	var kinds int
	add := func(n int64, unit *int64) {
		if n <= 0 {
			return
		}
		sum.Add(n, unit)
		units += n
		kinds++
		if unit != nil {
			price = unit
		}
	}
	add(l.ImageCalls, imagePrice)
	if tools := l.ToolCalls; tools.Total() > 0 {
		for _, tool := range [...]struct {
			key string
			n   int64
		}{
			{domain.ToolPriceKeyWebSearch, tools.WebSearch},
			{domain.ToolPriceKeyFileSearch, tools.FileSearch},
			{domain.ToolPriceKeyWebFetch, tools.WebFetch},
		} {
			unit, err := p.toolCallPrice(l.GroupID, tool.key)
			if tool.n > 0 && (err != nil || tool.n > math.MaxInt64-units) {
				return 0, false
			}
			add(tool.n, unit)
		}
	}
	if kinds > 1 && price != nil {
		avg, ok := sum.Round(units)
		if !ok {
			return 0, false
		}
		price = &avg
	}
	l.PricePerCallMillis = price
	return sum.Round(1)
}

// snapshotCacheWritePrices 缓存写价格快照（spec 2026-12-01-cache-ttl-billing
// R3.5/I3；applyBilling 的纯 helper——无 DB/时钟，可单测 + AllocsPerRun）：
//
//   - cc1h == 0（纯 5m 行 / 无缓存写）：p5 = rp.CacheWritePerM **指针别名**
//     （nil → NULL，零分配，既有语义逐字不变）；p1 = nil（本行无 1h 用量，
//     契约 NULL）；
//   - cc1h > 0（混合 / 纯 1h）：两价皆 nil → 双 NULL（**无价 ≠ 免费**）；否则
//     p5 = 缓存写**生效均价** `(cc5m×w5 + cc1h×生效1h + cc/2)/cc`（1 alloc）——
//     effective1h 在 1h 价 nil 时回退 5m（成本已按 R3.2 回退）；p1 = 价表解析
//     出的 1h 单价原值（**未打折**；nil → NULL）。N4 取舍：混合行可能「5m
//     折后价 + 1h 基础价」，两列不支持逐分量复算 cost——Cost 权威。
//
// 两分支对「负价脏数据」的语义差异是**既有契约**、不新增运行时兜底：混合分支的
// PriceSum 把 `*p <= 0` 一律按 0 计（负价不产生负快照）；纯 5m 分支（cc1h==0 且
// cc>0）沿用既有「无价 NULL / 负价原样别名」行为（该列自 BASE 起就是价表指针
// 别名，spec 要求逐字不变）。现实写路径双重校验 ≥0（service nonNeg + fetch
// cacheCost），差异只在脏库可见。
//
// cc/cc1h 由调用方钳制（0 ≤ cc1h ≤ cc）。
func snapshotCacheWritePrices(rp domain.ResolvedPrices, cc, cc1h int64) (p5, p1 *int64) {
	cc1h = min(max(cc1h, 0), cc) // 防御性兜底：调用方已保证，避免下面除零
	if cc1h > 0 {
		w5, w1 := rp.CacheWritePerM, rp.CacheWrite1hPerM
		if w5 == nil && w1 == nil {
			return nil, nil // 无价 ≠ 免费（不伪造 &0）
		}
		// 两个非负权重之和恰为 cc > 0，均价必在 [0,max(w5,w1,0)]，不会溢出。
		avg, _ := billing.CacheWritePriceSum(rp, cc-cc1h, cc1h).Round(cc)
		return &avg, w1
	}
	if cc > 0 {
		return rp.CacheWritePerM, nil
	}
	return nil, nil
}

// clampToolCounts 每类计数钳制（R2.4：MaxToolCallCountPerAttempt **每类独立**；
// 三类合计可达 3×上限）。唯一汇聚点是 buildLog——任何其它路径拿到的
// ToolCallCounts 都是未钳值。负数钳 0（防御性：计数只增不减，理论不可达）。
func clampToolCounts(t domain.ToolCallCounts) domain.ToolCallCounts {
	clamp := func(n int64) int64 { return min(max(n, 0), domain.MaxToolCallCountPerAttempt) }
	return domain.ToolCallCounts{
		WebSearch:  clamp(t.WebSearch),
		FileSearch: clamp(t.FileSearch),
		WebFetch:   clamp(t.WebFetch),
	}
}

// toolCallPrice 行缺失、非按次价或无单价返回 nil（分量 0、快照 NULL），无运行时兜底。
// 单价溢出则显式失败，由调用方决定该工具是否有实际用量。
func (p *Proxy) toolCallPrice(groupID int64, key string) (*int64, error) {
	rp, ok := p.bill.Resolver.ResolvePricesForGroup(groupID, key, 0, "", time.Now())
	if rp.Overflow {
		return nil, errPriceOverflow
	}
	if !ok || rp.Mode != domain.PriceModeCall {
		return nil, nil
	}
	return rp.PricePerCall, nil
}

// billingOverflow 与缺价一样不扣费；保留用量、可表示的快照和乘前成本，不改交付状态。
func (p *Proxy) billingOverflow(l *domain.UsageLog) {
	l.Cost = 0
	l.BillingTier = "price_overflow"
	p.log.Warn(errPriceOverflow.msg, logx.String("request_id", l.RequestID))
}

// applyMultiplierLog 倍率施加单点（spec 2026-08-18 raw_cost 列）：raw 显式传
// 参——三处倍率参数形态不同，读 l.Cost 作 raw 在 search 路径（该时刻 l.Cost
// 恒 0——buildLog 不设 Cost）恒失真。仅靠免费倍率放行时仍记实际消耗，但不再
// 重读倍率：在途调价不能让原本无可用付款主体的请求产生应扣金额。
func (p *Proxy) applyMultiplierLog(l *domain.UsageLog, raw int64) {
	l.RawCost = raw
	if l.FreeOnly {
		l.Cost = 0
		return
	}
	cost, ok := applyMultiplier(raw, p.bill.Balances.EffectiveMultiplier(l.UserID, l.GroupID))
	if !ok {
		p.billingOverflow(l)
		return
	}
	l.Cost = cost
}

// applyImageBilling 生图计费（统一 PriceEntry image 分量）。
//
// 读**显式分量** `l.ImageCalls` 而不是 `l.CallCount`（quality M-8）：后者已扩义为
// `ImageCalls + ToolCalls.Total()`（spec R6.1），在 images 行上两者今天恒等
// （buildLog 是唯一落值点，`/v1/images` 车道无工具计数），但读显式分量后
// "CallCount 扩义"不再隐式耦合本分支——将来若有人在 images 行带 ToolCalls，
// 这里也不会按图片单价给工具计时。
func (p *Proxy) applyImageBilling(l *domain.UsageLog) {
	if p.bill == nil || p.bill.Resolver == nil {
		return
	}
	model := l.MappedModel
	if model == "" {
		model = l.Model
	}
	if model == "" {
		return
	}
	rp, ok := p.bill.Resolver.ResolvePricesForGroup(l.GroupID, model, l.InputTokens, l.BillingTier, time.Now())
	if rp.Overflow {
		p.billingOverflow(l)
		return
	}
	if !ok || !rp.HasImagePrice() {
		p.log.Warn("billing image price lookup failed", logx.String("model", model))
		l.BillingTier = "no_price"
		return
	}
	if l.ImageCalls > 0 && rp.PricePerImage != nil {
		l.PricePerCallMillis = rp.PricePerImage
	}
	cost, ok := billing.ImageCostFromResolved(rp, l.InputTokens, l.OutputTokens, l.ImageCalls)
	if !ok {
		p.billingOverflow(l)
		return
	}
	p.applyMultiplierLog(l, cost)
}

// applyFunctionBilling 按次端点（/v1/alpha/search）计费：`l.CallCount` 在这里是
// **按次端点的本义**（每次 1），不是扩义后的「图片+工具」聚合值。
//
// 该 format 行 ToolCalls 恒 0：唯一落值点 buildLog 的 CallCount =
// usageTuple.calls + tools.Total()，而 search 车道只传 `usageTuple{calls: 1}`
// （forward_search.go），无工具车道、也不读 ToolCalls——扩义不改变本分支语义。
// （quality M-8 的另一半即此注释：保持读 CallCount，但不让它变成隐式耦合。）
func (p *Proxy) applyFunctionBilling(l *domain.UsageLog) {
	if p.bill == nil || p.bill.Resolver == nil {
		return
	}
	model := domain.CodexSearchModel
	rp, ok := p.bill.Resolver.ResolvePricesForGroup(l.GroupID, model, 0, "", time.Now())
	if rp.Overflow {
		p.billingOverflow(l)
		return
	}
	if !ok || rp.PricePerCall == nil {
		// codex-search 查无价 → 默认按次价兜底（$0.01/次，契约同旧快照兜底）
		v := domain.DefaultCodexSearchPricePerCall
		rp.PricePerCall = &v
	}
	if l.CallCount > 0 {
		l.PricePerCallMillis = rp.PricePerCall
	}
	cost, ok := billing.CallCostFromResolved(rp, l.CallCount)
	if !ok {
		p.billingOverflow(l)
		return
	}
	p.applyMultiplierLog(l, cost)
}

// buildLog 组装 UsageLog（record 与 finish 共用）。语义（mapping-mode
// 修订）：Model = 客户端请求模型（reqModel），MappedModel = 调用方直填的用量
// 映射身份（规格 §3 五行矩阵）——非 Search 选中尝试传 Selection.LogMappedModel
// 派生值（implicit/explicit identity/无映射为空；explicit 非 identity 记目标），
// Search 路径
// 传 mappedFor(reqModel, sel.Model)（既有语义不变），本地预选中拒绝传空。
// buildLog 不再自行推断。u 传值（GC 削减 指针逃逸 1 alloc；零值 = 无用量）。
// 统一计费模型（spec 2026-08-13）：image token 分量（ii/io，images 格式专用，
// resp 路径恒 0）并入 Input/OutputTokens；功能调用
// 计数（calls = 图片张数：resp 检测旁路计数 先行 / images 格式直连与
// codex 路径 data 数组长 / 流式 completed 事件数）落 CallCount（不入 TotalTokens）。
//
// **TotalTokens 的唯一计算点**（spec 2026-12-07-stats-cache-accounting D2/D3）：
// 分解式（in/out 是函数体里的局部量）与下面的规范串等价，二者同值：
//
//	in, out := it + ii, ot + io
//	TotalTokens = in + cr + cc + out
//	            = (it + ii) + cr + cc + (ot + io)
//	            = gross 输入分量（净输入 + 缓存读 + 缓存写）+ 输出分量
//
// 六种格式**同义**——anthropic/chat/responses 的 it 都是净额（Anthropic 语义
// cache_read ∉ input_tokens；chat/responses 经 deductCacheTokens 归一），
// 所以 gross 输入必须在这里补回 cr/cc；images 车道的 image token 分量（ii/io）
// 已并入 in/out，随同一算式计入。上游下发的 `total_tokens` **一律不落库**
// （usageTuple 无该字段：口径唯一 ⇒ 不存第二份真相）。历史行（2026-12-07 之前）
// 按旧口径保留，**不回填**——读面存在跨期跳变，见 openapi 契约描述。
//
// **缓存分量的非负归一发生在 token 解析处**（spec 2026-12-07-stats-cache-backlog
// D9，逆转上一单 D7 的钳点结论）：`usage_extract.go` 的四个读点——流式共用的
// `usageFieldsFromInterval`（cr/cc）、`scanAnthropicUsageFrame` 的
// `cache_read_input_tokens`（cr）、非流式的 `chatUsageFromResponse` 与
// `responsesUsageFromResponse`（cr/cc）——读完即用 `clampCacheCount` 钳非负，**返回值就是
// 钳后值**。`TotalTokens` 因此不含负缓存分量；本函数只做合成，**不**再钳 cr/cc
// （第二处钳制会让日志面的语义与提取面分叉，并留下「日志=0、outcome 仍为负」
// 的双份真相）。归一必须留在这里之前的原因：`AttemptOutcome.Validate()` 要求
// token 分量 ≥0，chat 车道与 WS 轮在 `buildLog` 之前就会因负值返回错误而**整行
// usage_logs 不落**（codex HTTP 的错误被丢弃，行照落但列仍为负）。钳制与落库
// 同源 ⇒ 恒等式 `TotalTokens = InputTokens + CacheReadTokens +
// CacheCreationTokens + OutputTokens` 在所有新行成立。计费与额度本就钳到同值
// （`billing.CostFromResolvedCacheTTL` 入口按分量钳 0，额度只吃 `Cost`），
// 成本零变化。（同函数仍钳 `cc1h` 与 `clampToolCounts`，不属此列。）
//
// 宿主工具调用（spec 2026-11-29 §4.1）：**唯一落值点**——
//
//	CallCount  = u.calls + clampToolCounts(u.tools).Total()
//	ImageCalls = u.calls
//	ToolCalls  = clampToolCounts(u.tools)
//
// 两字段是**不落库**的计费中间态（先例 AttemptOrdinal），applyBilling 用它把
// CallCount 拆成图片/工具两个可独立计价的分量。钳制（clampToolCounts）只在这
// 一处发生——所有生产者的 ToolCallCounts 都是未钳值。
func (p *Proxy) buildLog(reqID string, groupID, accountID int64, reqModel, mappedModel string, format domain.RequestFormat, status int, et domain.ErrorType, u usageTuple, start time.Time) *domain.UsageLog {
	tools := clampToolCounts(u.tools)
	// 1h 明细列只归一**新列**（spec 2026-12-01-cache-ttl-billing R1.7）：既有
	// CacheCreationTokens 保持原始落值行为（u.cc 原样）；cc1h 是 cc 的子集，
	// u.cc<0 时新列也不得为负。
	cc1h := min(max(u.cc1h, 0), max(u.cc, 0))
	// 同一子表达式只写一次：in/out 既是 InputTokens/OutputTokens 的落值，也是
	// TotalTokens 算式的两个输入（零分配，纯局部量）。
	in, out := u.it+u.ii, u.ot+u.io
	return &domain.UsageLog{
		RequestID: reqID, GroupID: groupID, AccountID: accountID,
		Model: reqModel, MappedModel: mappedModel, Format: format, StatusCode: status, ErrorType: et,
		LatencyMS: time.Since(start).Milliseconds(),
		// TotalTokens 的唯一计算点（见本函数 doc）：gross 输入 + 输出。
		InputTokens: in, OutputTokens: out,
		TotalTokens:     in + u.cr + u.cc + out,
		CacheReadTokens: u.cr, CacheCreationTokens: u.cc, CacheCreation1hTokens: cc1h,
		CallCount:  u.calls + tools.Total(),
		ImageCalls: u.calls,
		ToolCalls:  tools,
		CreatedAt:  time.Now(),
	}
}

// mappedFor 判定映射关系：实际使用的模型（used）非空且与请求模型（req）不同
// → 返回映射后模型；无映射/失败路径（used 为空或与请求相同）→ 空。精确比较
// 足够——ModelMapping 匹配语义即大小写敏感等值（selection.go）。 后仅
// Search 终态日志消费（规格 §3：Search 不改日志/计费语义）。
func mappedFor(req, used string) string {
	if used != "" && used != req {
		return used
	}
	return ""
}

// usageIdentity 单次选中尝试的用量映射身份（UsageLog.MappedModel 直填值）：
// Search 保持既有 mappedFor 推断（固定 codex-search 计费/日志语义，规格 §3）
// 且不触达 Selection 身份方法；其余格式直接取 Selection.LogMappedModel
// （单查找派生，implicit 留空）。failoverLoop 共享骨架
// （chat+search 终态）按 format 分流。
func usageIdentity(format domain.RequestFormat, sel *api.Selection, reqModel string) string {
	if format == domain.FormatOpenAISearch {
		return mappedFor(reqModel, sel.Model)
	}
	return sel.LogMappedModel(reqModel)
}

// record 记录一条用量日志（无并发槽的失败路径；有槽路径走 finish）。
// ctx 提供鉴权 KeyMeta（user_id/key_id 归属；401 等鉴权失败路径无 KeyMeta）。
// 落库路由与 finish 同走 routeLog 单写点。**本地
// 预用量拒绝（429/402 等，见 recordRejected）不在此路径**——无用量可记的
// 拒绝不产生明细，避免拒绝风暴打爆 pending。
func (p *Proxy) record(ctx context.Context, reqID string, groupID, accountID int64, reqModel, mappedModel string, format domain.RequestFormat, status int, et domain.ErrorType, commit CommitState, latencyMS int64, u usageTuple, start time.Time) {
	p.recordLog(withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, accountID, reqModel, mappedModel, format, status, et, u, start)), commit))
}

// recordRejected 记录一条**本地预用量拒绝**（401 鉴权失败/额度耗尽/并发超限/
// 余额 402/tier reject/缺价/无账号：请求未接触上游、未消费任何 token、cost 恒
// 0）。双轨（分表设计）：①统计聚合（usagestat 请求/错误计数语义不变）
// ②错误明细投递 errlog worker 落 err_logs——**不产生 usage_logs 明细**、不进
// billed/非 billed pending。拒绝风暴（压测 2026-08-11：单 key 限流
// 161k req/s → 60s 冲至 9.8M pending 行 / RSS 7.5GB，usage_logs 表 120.7M→
// 144.5M 行膨胀）每请求一条 usage_logs 明细即无界积压与写放大源头；err_logs
// 为独立瘦表 + 有界队列背压（队列满丢弃采样），风暴不淹没 DB 不爆内存——
// 审计明细补回但不回到 usage_logs 主链路。msg 为拒绝文案（error_message 审计
// 字段，域内截断 500）。
func (p *Proxy) recordRejected(ctx context.Context, reqID string, groupID, accountID int64, reqModel, mappedModel string, format domain.RequestFormat, status int, et domain.ErrorType, latencyMS int64, u usageTuple, start time.Time, msg string) {
	if !p.cfg.UsageCapture {
		return
	}
	l := logWithCtx(ctx, p.buildLog(reqID, groupID, accountID, reqModel, mappedModel, format, status, et, u, start))
	if msg != "" {
		m := domain.TruncateErrMsg(msg)
		l.ErrorMessage = &m
	}
	p.enqueueRejectedErr(l) // 明细（err_logs 普通队列：风暴采样丢弃面）
}

// enqueueRejectedErr 拒绝行投递（架构审查：拒绝类行走普通队列——风暴采样
// 丢弃；与双轨行豁免通道分离）。nil worker（未装配）→ no-op。
func (p *Proxy) enqueueRejectedErr(l *domain.UsageLog) {
	if p.errlog != nil {
		p.errlog.EnqueueRejected(l)
	}
}

// recordLog 用量落库路由入口（record 无并发槽失败路径与 failover 耗尽路径共用；
// 有槽路径 finish 直调 routeLog）。调用方须已填 ErrorMessage（错误文本落盘；
// 成功路径 nil 恒空）。
func (p *Proxy) recordLog(l *domain.UsageLog) {
	if !p.cfg.UsageCapture {
		return
	}
	p.routeLog(l)
}

// routeLog 分表统一路由（usage_logs 成员资格 = **可计费判据**，与 cost 无关——
// cost>0 判定会漏掉免费分组（倍率 0 的成功行）与 0 token 成功行（空响应））：
//   - 可计费（spec-stream-failure-truth §5.2/§5.4，SQL 语义逐字对齐）：
//     error_type = 'none' OR commit_state IN ('sent_ambiguous',
//     'response_started')。**计费资格与 error_type 解耦**：
//     已交付的失败（业务帧已写）照常计费，未交付的失败只留错误明细。
//     🚨 commit_state IS NULL = **未知**（历史行/未接事实的路径）——不得解释为
//     not_sent/upstream_responded，也不得回填重判；这里只取保守判定「不计费」。
//     单写点：billable 行一律经 rec.Record 入队，入队前盖 Billed 出生标记；扣费
//     由 billing worker 从账本游标消费。
//   - err_logs = 全部错误明细（error_type != none）：4xx/5xx/429/network + 已交付
//     的失败（双轨，与既有 abort 行为同构）——豁免队列恒落盘。
//   - usage_stats = 离线聚合（spec 2026-08-14）：请求路径零统计计算/投递——
//     放行行由离线 worker 从 usage_logs 重建（全字段含 TTFT/call_count）；纯错误行
//     （尚未双轨的失败）从 err_logs 重建（count 语义）；拒绝行随 err_logs 采样丢样
//     （口径注释见 recordRejected）。
func (p *Proxy) routeLog(l *domain.UsageLog) {
	if logBillable(l) {
		// 出生标记盖章（spec §一）：Billed = !(计费捕获开 && 有用户归属)。
		// true = 出生即结算吸收态（计费关闭/匿名行本就不扣，游标零消费顺带
		// 省一次循环）；false = 待对账，billing worker 游标消费。
		l.Billed = !(p.cfg.BillingCapture && l.UserID > 0)
		p.rec.Record(l) // 唯一持久化入口（usage_logs 落库；quota 只走 finish 的 AddQuota）
	}
	if l.ErrorType != domain.ErrNone {
		p.enqueueErrLog(l) // 全部错误明细 → err_logs（豁免通道）
	}
}

// WS 计价、配额扣减与 usage_logs 成员资格必须同判。
func logBillable(l *domain.UsageLog) bool {
	return l.ErrorType == domain.ErrNone || commitStateBillable(l.CommitState)
}

// commitStateBillable 报告一行是否已交付（可计费半支；error_type = none 的
// 成功行由 routeLog 直接放行，不经过本函数）。判据 = 值 ∈ {sent_ambiguous,
// response_started}——即「网关下行写成功」，**不是**「客户端
// 已实际收到」（TCP 缓冲下写成功不对端消费）。
//
// nil（未知）与 not_sent / upstream_responded 一律不可计费：前者是历史行与未接
// 事实路径的保守判定（spec §5.4），后两者均未向下游交付业务内容，不能据此判断
// 上游是否收到请求或网关是否写出错误。
func commitStateBillable(s *string) bool {
	if s == nil {
		return false
	}
	switch *s {
	case CommitSentAmbiguous.String(), CommitResponseStarted.String():
		return true
	default:
		return false
	}
}

// commitStateOf 把一次尝试终态的 CommitState 折算成持久化字符串值（nil =
// 未知：非法值不写列，保持 NULL 语义——不回填、不重判）。
func commitStateOf(c CommitState) *string {
	if !c.Valid() {
		return nil
	}
	s := c.String()
	return &s
}

// commitStateFor 一次尝试的交付事实 → 持久化 commit_state（spec §5.2/§5.3）。
// 三个入参都是**真实事实**：framesSent 来自 sserelay.Output.BusinessFrameSent()
// 或 relayWS 的 businessN>0；writeFailed 来自 Output.WriteFailed() / WS 出口的
// 下行写失败事实；clientCancel 表示「客户端侧结束本次尝试」（ResultClientCancel
// 或序 0a/0c）。这是**唯一**折算入口——任何出口不得再自建第二套分支。
//
//	已写业务帧 + 写失败 / 非客户端结束 ⇒ sent_ambiguous（已交付，去向不确定）
//	已写业务帧 + 客户端结束（链路未断） ⇒ response_started
//	零业务帧 + 客户端结束             ⇒ not_sent（未交付业务内容，不可计费）
//	零业务帧 + 非客户端结束           ⇒ upstream_responded（已有响应，未交付业务内容，不可计费）
func commitStateFor(framesSent, writeFailed, clientCancel bool) CommitState {
	if !framesSent {
		if clientCancel {
			return CommitNotSent
		}
		return CommitUpstreamResponded
	}
	if writeFailed || !clientCancel {
		return CommitSentAmbiguous
	}
	return CommitResponseStarted
}

// clientEnded 把出口判定 + 归因结论折算成 commitStateFor 的 clientCancel 入参：
// 序 0a（直接取消）与序 0c（下游写不进去，归因 abort）都是客户端侧结束本次尝试；
// 序 0b（网关超时）与序 1–5（上游失败）不算。派生只做这一次，调用点不重复分支。
func clientEnded(exit streamExitKind, f streamFailure) bool {
	return exit == streamExitClientCancel || f.ET == domain.ErrAbort
}

// logStatusForFailure 失败行的 status_code：客户端侧结束仍记 200（响应头早已提交，
// 既有语义），其余取归因状态（序 1/序 5 为 0，§3.1 不合成）。
func logStatusForFailure(f streamFailure) int {
	if f.ET == domain.ErrAbort {
		return http.StatusOK
	}
	return f.Status
}

// withCommit 给已构建的日志行补交付事实（出口事实源 = AttemptOutcome.Commit /
// sserelay.Output 的写出事实）。传值而非散落的字面量，保证「同一事实只有一个
// 折算函数」（commitStateOf）。
func withCommit(l *domain.UsageLog, c CommitState) *domain.UsageLog {
	l.CommitState = commitStateOf(c)
	return l
}

// enqueueErrLog 错误明细投递（架构审查：上游错误/双轨行走豁免队列——不参与
// 拒绝风暴采样丢弃，恒落盘；与拒绝行采样通道分离）。nil worker（未装配）→
// no-op。仅错误行调用（成功路径零开销）。
func (p *Proxy) enqueueErrLog(l *domain.UsageLog) {
	if p.errlog != nil {
		p.errlog.EnqueueError(l)
	}
}

// ctxKeyReqMeta 由 guardPipeline 在入口 ctx 绑定一次，不写回传输请求。
// 同一个 reqMeta 携带归属与归一化 service_tier；hasTier 保持非计费路径 BillingTier 空语义。
type ctxKeyReqMeta struct{}

// admittedKey 只保留鉴权后仍要用的事实。状态、组资格和额度每次用当次完整 KeyMeta 校验。
type admittedKey struct {
	KeyID, UserID, GroupID  int64
	UserMaxConc, KeyMaxConc int
	ProtocolConverts        []domain.ProtocolConvert
	ServiceTierForce        *domain.ServiceTierForceMatcher
}

func projectKey(m domain.KeyMeta) admittedKey {
	return admittedKey{
		KeyID: m.KeyID, UserID: m.UserID, GroupID: m.GroupID,
		UserMaxConc: m.UserMaxConc, KeyMaxConc: m.KeyMaxConc,
		ProtocolConverts: m.ProtocolConverts, ServiceTierForce: m.ServiceTierForce,
	}
}

type reqMeta struct {
	meta         admittedKey
	held         gatePermits          // 当前持有的实际计数器；等待期间为空。
	wait         *admissionWait       // 只在首次受阻时创建；读体期间暂停预算。
	format       domain.RequestFormat // 重验时只比较本客户端的有效转换方向。
	tier         billing.Tier
	AffinityHash uint64
	clientIP     string // 客户端 IP（guardPipeline 入口鉴权前提取；401 及全部拒绝路径带）
	// payerID 付款主体决议结果（spec 2026-12-12-org-shared-balance §5，K4/K2）：
	// 0 = 非组织（个人付款或仅限免费）；> 0 = 组织 id（组织共享余额）。
	// **唯一写点**是 guardPipeline 的 ResolvePayer（每请求恰一次）；出生盖章读它
	// （logWithCtx 的 payer_kind/payer_id），结算侧永不重解析。
	payerID int64
	// 分组级 service_tier 强制覆盖决议（读请求阶段记录，与计费装配无关）：
	// forceTier = 命中后的归一化档位，TierAuto 表示未命中，不注入 wire。
	// forceDefer = 命中且最终可能落在 responses 且全局策略非空 —— policy 延迟到
	// 路由定稿后执行（零值 = 未命中/非延迟，语义与现状一致）。
	forceTier   billing.Tier
	forceDefer  bool
	hasTier     bool
	freeOnly    bool // guardPipeline 仅靠免费倍率放行；与 payerID 一起冻结，含 WS 后续轮。
	HasAffinity bool
	clamped     bool // 入口钱包决议冻结；重新应用于当前上限。
	tierAction  tierAction
	// 对话标识（设计 §2，spec §5.1）：入口按六个来源取第一个非空并只记录来源——
	// convHeader 是头值（本身是 string，零复制），convBody 是体/首帧中原始字符串值
	// 的切片（含引号；引用请求体或 WS 首帧，二者在请求期间存活且不是池化缓冲）。
	// 首次构造 Codex 对话键时才把体值解码到 convHeader；计费仍需从 convBody 完整解码 JSON。
	hasConv    bool
	convHeader string
	convBody   []byte
	bookKey    sdkbridge.BookKey // 仅本跳复用；换号时缓存域可能改变。
	// BPS 只认显式会话。头与 convHeader 同源；体另借用同一原体，不能被 prompt_cache_key 遮蔽。
	bpsSource byte
	bpsBody   []byte
	bpsKey    [32]byte // 仅请求作用域；定型出口和准备 SDK 共用，不含账号或缓存域。
	// Borrowed only until completion. Header selection is Session-Id first,
	// unlike convHeader. Body aliases reuse convBody, not the whole JSON.
	ingressHeaders http.Header
	bodyKey        uint8 // frameAffinityKeys index, valid only when convBody is present
	headerKey      uint8 // selected sessionHeaders index + 1; zero means no header
	plainModel     bool  // direct REST model is a validated, non-empty, unescaped string
	riskObserved   bool
}

// payerKindOrg 是 usage_logs.payer_kind 的**唯一非 NULL 值**（spec 2026-12-12
// §3 K2 冻结值域：NULL = 个人付款，'org' = 组织付款）。值域本身由 0017 的
// usage_logs_payer_check 在 DB 侧收死（第三条值会让行永久滞留未结算）。
//
// P5 起这个字面量上提到 `domain.PayerKindOrg`（报表徽标 `domain.UsageLog.PayerIsOrg`
// 与读面共用同一份词表）；本别名只为守住「proxy 只有这一个写点」的既有可读性，
// **不是**第二份定义——别在别处再造一个 "org" 字面量。
const payerKindOrg = domain.PayerKindOrg

// logWithCtx 从 ctx 读请求元数据填日志归属（user_id/key_id；context 传递
// ——不改变 Call/buildLog 签名；无 KeyMeta 的路径保持 0）+ 客户端 IP
// （client_ip——guardPipeline 入口提取，全部日志路径恒带）+ service_tier
// 归一化值填 BillingTier（计费启用路径；无 tier 的路径保持空）+ **付款主体出生快照**
// （payer_kind/payer_id，K2：唯一写点）。rm 为指针（handleFormat 原地补
// tier，单次 context 写入；全程请求 goroutine 内同步访问）。
func logWithCtx(ctx context.Context, l *domain.UsageLog) *domain.UsageLog {
	if rm, ok := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); ok {
		l.UserID = rm.meta.UserID
		l.KeyID = rm.meta.KeyID
		l.ClientIP = rm.clientIP
		l.FreeOnly = rm.freeOnly
		if rm.hasTier {
			l.BillingTier = rm.tier.String()
		}
		// 付款主体出生冻结（spec 2026-12-12-org-shared-balance §5，K2）：请求出生
		// 那一刻定一次、此后**永不重解析**（结算侧只按这两列分车道）。两列可空成对：
		// > 0 才盖章（0 = 个人付款 ⇒ 保持 nil ⇒ SQL 落 NULL，与今天的每一行一致）。
		// 显式判 > 0 而不是 != 0：负数/非法值绝不该被写成组织付款（0017 的 CHECK 也
		// 会拒绝）。P3 已接线：rm.payerID 由 guardPipeline 的 ResolvePayer 每请求写
		// 一次（> 0 = 组织付款），本分支是 payer_kind/payer_id 的**唯一**出生点。
		if rm.payerID > 0 {
			kind := payerKindOrg
			id := rm.payerID // 拷贝：出生快照不得随 rm 后续变化
			l.PayerKind = &kind
			l.PayerID = &id
		}
	}
	return l
}

type formatError struct {
	status int
	msg    string
}

func (e *formatError) Error() string { return e.msg }

var (
	errInvalidKey     = &formatError{status: http.StatusUnauthorized, msg: "invalid gateway key"}
	errTooMany        = &formatError{status: http.StatusTooManyRequests, msg: "no available account"}
	errConcurrency    = &formatError{status: http.StatusTooManyRequests, msg: "concurrency limit exceeded"}
	errQuotaExhausted = &formatError{status: http.StatusTooManyRequests, msg: "key quota exhausted"}
	errBody           = &formatError{status: http.StatusRequestEntityTooLarge, msg: "request body too large"}
	// errUpgradeRequired 400：resp-ws 端点收到非升级请求（本地拒绝，无记录）。
	errUpgradeRequired = &formatError{status: http.StatusBadRequest, msg: "websocket upgrade required"}
	// errOrgPayerUnavailable 402：组织付款不可用（kill switch/无钱包/余额<=0/
	// 成员额度用尽且 fallback_personal=false）。与余额不足共用 402 状态，**文案
	// 区分**（客户端据此知道该找组织 owner 充值/调额度，而不是自己充值）。
	// 任何车道（含 search 的 precheckBalance=false）都走这一路——组织拒付绝不
	// 能静默退化成扣成员个人余额（spec §5 S-N2）。
	errOrgPayerUnavailable = &formatError{status: http.StatusPaymentRequired, msg: "organization balance unavailable"}
	// errGroupNotFound 404：**已授权但调度器快照缺失/未加载**（仅 /v1/models 与
	// gemini 发现面的 sched.GroupModels 未命中——对齐 Select 的 ErrGroupNotFound
	// 语义）。「组不存在」不再是 404 的来源：软删组键的组资格是 false ⇒ 先被
	// 403 group not entitled 拦下。
	errGroupNotFound = &formatError{status: http.StatusNotFound, msg: "group not found"}
	// errGroupNotEntitled 403：组资格不通过（guardPipeline 鉴权后、quota 前的
	// 分支；/v1/models 与 gemini 发现面同判）。KeyMeta.GroupEntitled 零值 =
	// 拒绝（fail-closed）——未授予私有组 / 组软删 / 组织授予失效都落到这里。
	// 文案刻意不泄露组名/成员/可见性。错误分类用 domain.ErrAuth（403 与 401
	// 同属「凭据/授权」失败；不新增 ErrorType 枚举——那是公共契约）。
	errGroupNotEntitled = &formatError{status: http.StatusForbidden, msg: "group not entitled"}
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// encodedError 预编码错误响应（静态错误体 init 时编码一次，热路径零反射）。
type encodedError struct {
	status int
	body   []byte
}

// errBodies 静态本地拒绝错误的预编码响应体（与 writeJSON 逐字节同构：
// json.NewEncoder(map) + 尾随换行）。动态 body 的 4xx 透传与 handleSelectError
// 的临时 formatError 仍走 writeJSON 反射路径（错误路径，非热路径）。
var errBodies = func() map[*formatError]encodedError {
	enc := func(e *formatError) encodedError {
		var buf bytes.Buffer
		_ = json.NewEncoder(&buf).Encode(map[string]any{"error": map[string]any{"message": e.msg, "type": "gateway_error"}})
		return encodedError{status: e.status, body: buf.Bytes()}
	}
	return map[*formatError]encodedError{
		errInvalidKey:          enc(errInvalidKey),
		errTooMany:             enc(errTooMany),
		errConcurrency:         enc(errConcurrency),
		errQuotaExhausted:      enc(errQuotaExhausted),
		errBody:                enc(errBody),
		errNoPrice:             enc(errNoPrice),
		errInsufficientBalance: enc(errInsufficientBalance),
		errServiceTierRejected: enc(errServiceTierRejected),
		errUpgradeRequired:     enc(errUpgradeRequired),
		errGroupNotFound:       enc(errGroupNotFound),
		errGroupNotEntitled:    enc(errGroupNotEntitled),
		errOrgPayerUnavailable: enc(errOrgPayerUnavailable),
	}
}()

func writeErr(w http.ResponseWriter, e *formatError) {
	if pe, ok := errBodies[e]; ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(pe.status)
		_, _ = w.Write(pe.body)
		return
	}
	writeJSON(w, e.status, map[string]any{"error": map[string]any{"message": e.msg, "type": "gateway_error"}})
}

// --- 辅助 ---

// usageTuple 单次尝试的用量元组（统一计费模型输入）。字段逐项具名带注释——
// 原名 it/ot/tt/cr/cc/ii/io 单字母连排，读者无从辨认，勿再吞回连排。
//
// **没有 total 字段**（spec 2026-12-07-stats-cache-accounting §2）：total 是
// 派生量，唯一计算点在 buildLog（gross 输入 + 输出）。上游下发的 `total_tokens`
// 一律丢弃——同列不同义的历史缺陷就是「透传 vs 自算」并存造成的。
type usageTuple struct {
	// it 净额输入（mess 侧 = 未含缓存的 input_tokens；chat/responses 侧经
	// deductCacheTokens 归一回净）。gross（含缓存读/写）只在 buildLog 合成 total
	// 时用 cr/cc 还原；只有 protoconv **出站**的 resp input_tokens 是 gross
	// （gross↔net 的协议口径段见 internal/protoconv/protoconv.go）。
	it int64
	ot int64 // output tokens
	cr int64 // cache read tokens（cache_read_input_tokens / cached_tokens；缺失 = 0）
	cc int64 // cache write tokens（cache_creation_input_tokens / cache_write_tokens；缺失 = 0）
	// cc1h 缓存写入中 1h TTL 的子集（spec 2026-12-01-cache-ttl-billing R1.7；
	// cc1h ≤ cc）：只在 Anthropic 车道由采集状态机出口 finalize 给出，其余车道
	// 恒 0。buildLog 只把它钳进新列，不改 cc 既有落值行为。
	cc1h int64
	// calls 功能调用计数（统一计费模型 spec 2026-08-13；当前唯一生产者 = 图片张数：
	// resp 检测旁路 spec §6 / images 格式直连与 codex 路径 data 长 / 流式
	// completed 事件数；search 端点接入后 = 1）。落 CallCount，不入 TotalTokens。
	calls int64
	// tools 宿主（hosted）工具调用拆分（spec 2026-11-29 hosted-tool-call-billing）：
	// Responses output item（web_search_call/file_search_call + done 帧 + completed
	// 取代）与 Anthropic usage.server_tool_use 两键。**未钳值**——钳制唯一发生在
	// buildLog 的 clampToolCounts；落 CallCount 的工具分量与 ToolCalls 拆分。
	tools domain.ToolCallCounts
	// 图片生成分量（images 格式）：ii/io = image token 分量
	// （input/output_tokens_details.image_tokens）；text token 分量恒 0——
	// images 请求只计 image 分量。total 由 buildLog 按规范串
	// `(it + ii) + cr + cc + (ot + io)` 合成（= gross 输入 + 输出；image tokens
	// 计入、张数不计）；quota 口径：张数不入 TotalTokens。
	// resp 检测路径 ii/io 恒 0（
	// 实证 responses 路径无 image_tokens）。ii/io 由 buildLog 并入 in/out。
	ii int64 // image input tokens 分量
	io int64 // image output tokens 分量
}

// recordStreamAbort 上游流中止记录（客户端断开/上游停滞统一入口）：先已收
// 到的 usage 帧照常计费。u 为 Observer 已累积的用量元组（此前传
// nil → tokens 全 0 → 中止路径消费不扣费；buildLog 填 l.Cost 由 finish 的
// applyBilling 承担）。groupID 由各 caller 作用域传入（此前硬编码
// 0 → 中止路径组倍率查找恒 miss → 组倍率 ≠10000 时计费与正常路径不一致）。
// MappedModel = 当轮选中尝试的用量身份（非 Search 全走本入口）。
//
// commit 是本次尝试的交付事实（§5.2：计费资格由它决定，不再由 error_type
// 决定）：写过业务帧的失败照常计费（sent_ambiguous），一帧未写出的失败不计费。
func (p *Proxy) recordStreamAbort(ctx context.Context, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, format domain.RequestFormat, u usageTuple, ttft *int64, commit CommitState, err error) {
	// 日志面脱敏（spec custom-request-patch §8「落库/打日志前」）：上游在流内错误
	// 载荷（sserelay.PayloadError.Message）里回显的账号 key 不得进进程日志。
	// 只在中止路径（罕见）且命中时改字段形态；其余保持 logx.Error(err) 原样。
	warnErr := logx.Error(err)
	if key := upstreamKeyOf(sel); key != "" && err != nil && strings.Contains(err.Error(), key) {
		warnErr = logx.String("error", redactPatchKey(err.Error(), key))
	}
	p.log.Warn("upstream stream aborted", logx.String("request_id", reqID), warnErr)
	l := withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), format, 200, domain.ErrAbort, u, start)), commit)
	l.TTFTMS = ttft
	// 中止行必须留因（§3.2）：abort 落可读结论，**不**落库内部文案（用户实证：
	// 该列出现 `failed to get reader: failed to read frame header: EOF`）。原始
	// error 仍在上一行的进程日志里（Warn，含完整错误链），不在用户可见字段。
	l.ErrorMessage = userFacingFailureMessage(domain.ErrAbort, err)
	p.finish(ctx, start, sel, l)
}

// handleSelectError 选号失败写出（format 是**客户端**协议：gemini 走 google
// 信封、其余四格式原样 writeErr）。哨兵必须原样透传——`writeErr` 对
// `errBodies` 的 pointer-keyed 预编码表查表，新建指针必 miss。
func (p *Proxy) handleSelectError(w http.ResponseWriter, err error, format domain.RequestFormat, rejected scheduler.RejectionSet) {
	noAccount := errors.Is(err, api.ErrNoAvailable) || errors.Is(err, api.ErrAttemptsExhausted)
	if noAccount {
		p.admission.noAccount(rejected)
	}
	if w == nil { // WS writes its own event after recording the rejection.
		return
	}
	switch {
	case noAccount:
		w.Header().Set("Retry-After", "1")
		writeGatewayTypeError(w, format, errTooMany)
	case errors.Is(err, api.ErrPlanNotReady):
		w.Header().Set("Retry-After", "1")
		writeGatewayTypeError(w, format, &formatError{status: http.StatusServiceUnavailable, msg: selectErrorMessage(err)})
	default:
		writeGatewayTypeError(w, format, &formatError{status: statusFor(err), msg: selectErrorMessage(err)})
	}
}

// selectErrorMessage 选号失败的错误文案（HTTP 响应与 WS 错误帧共用；statusFor
// 同款语义：格式不可用/组不存在 → 404，无可用/耗尽可能 → 429，计划未就绪 →
// 503（编译滞后，可重试），耗尽可能 distinct 于组不存在）。
func selectErrorMessage(err error) string {
	switch {
	case errors.Is(err, api.ErrPlanNotReady):
		return "routing plan not ready"
	case errors.Is(err, api.ErrFormatUnavailable):
		return "no account supports this request format"
	case errors.Is(err, api.ErrNoAvailable), errors.Is(err, api.ErrAttemptsExhausted):
		return "no available account"
	default:
		return "group not found"
	}
}

// statusClientClosedRequest 客户端在首字节前断开（nginx "client closed request"
// 约定；499 非标准码）：SDK 请求阶段（上游响应前）断连的 usage 记录状态码。
// 客户端已断——不写 HTTP 响应，只进日志（error_type=abort；tokens 必然 0 →
// cost=0 不计费）。分类正确性修复（E 项）：不得按连接级网络错误处理
// （不 failover、不 MarkResult、不冷却）。
const statusClientClosedRequest = 499

func statusFor(err error) int {
	switch {
	case errors.Is(err, api.ErrPlanNotReady):
		return http.StatusServiceUnavailable
	case errors.Is(err, api.ErrFormatUnavailable), errors.Is(err, api.ErrGroupNotFound):
		return http.StatusNotFound
	case errors.Is(err, api.ErrAttemptsExhausted), errors.Is(err, api.ErrNoAvailable):
		return http.StatusTooManyRequests
	default:
		return http.StatusTooManyRequests
	}
}

// statusOf 提取上游错误的状态码：优先 StatusCode() 方法；openai-go/anthropic
// v1.x 的 apierror.Error 用 StatusCode 字段暴露，退回反射读取。反射仅在错误
// 路径（罕见）执行，不占热路径。
func statusOf(err error) int {
	type statusCoder interface{ StatusCode() int }
	var sc statusCoder
	if errors.As(err, &sc) {
		return sc.StatusCode()
	}
	v := reflect.ValueOf(err)
	for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && !v.IsNil() {
		v = v.Elem()
	}
	if v.IsValid() && v.Kind() == reflect.Struct {
		if f := v.FieldByName("StatusCode"); f.IsValid() && f.Kind() == reflect.Int {
			return int(f.Int())
		}
	}
	return 0 // 连接级/超时错误
}

// streamUpstreamStatus 归一「流式非接受响应」交 pipeline 前的状态码：上游
// 2xx-非-200（201/204/206…）不是合法 SSE 接受态，归一为 502，避免 pipeline
// 收到「失败 + 2xx」被 attempt_outcome 拒绝（§3.7）。其余状态原样透传。
func streamUpstreamStatus(code int) int {
	if code >= 200 && code <= 299 && code != http.StatusOK {
		return http.StatusBadGateway
	}
	return code
}

// upstreamBody 提取上游错误响应的原始 body：openai.Error / anthropic.Error 的
// RawJSON() 即收到的未修改 JSON 原文（apierror.Error.JSON.raw），4xx 透传用。
// 连接级/超时错误无 body，返回 nil。
func upstreamBody(err error) []byte {
	type rawJSONer interface{ RawJSON() string }
	var rj rawJSONer
	if errors.As(err, &rj) {
		if s := rj.RawJSON(); s != "" {
			return []byte(s)
		}
	}
	return nil
}

// upstreamErrMsg 提取上游错误 body 的 message（规则 when.error_message_contains
// 匹配用）：OpenAI/Anthropic 错误格式均为 {"error":{"message":...}}。
func upstreamErrMsg(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	s := gjson.GetBytes(body, "error.message").String()
	if s == "" {
		s = gjson.GetBytes(body, "message").String()
	}
	return s
}

// causeMessage 把一次尝试的真实失败原因归一成 err_logs.error_message 的文本
// （中止行唯一可读原因）。取值优先级：
//
//	① 信封里的 upstream message（*HTTPError / *sserelay.PayloadError 等实现
//	   rawJSONer 的错误）——`HTTPError.Error()` 只有 "codexsdk: upstream HTTP 500"
//	   这种无信息量包装，原文只挂在 Raw 上；
//	② err.Error() 全文（关闭帧描述、网络错误、context.Canceled 等无信封错误）；
//	③ 两者都空 ⇒ nil（保持 NULL 语义，不写空串）。
//
// 域内截断 500 字（domain.ErrMsgMaxLen）。nil err ⇒ nil：成功/无原因路径不写。
//
// 为什么不在各出口自己拼：error_message 会进 rules 的 error_message_contains
// 匹配，用户面 err_logs 脱敏也走同一策略——口径必须单一，否则同一故障在不同
// 出口命中不同规则。
func causeMessage(err error) *string {
	return optionalMessage(diagnosticText(failureMessage(err), ""))
}

// failureMessage 只选完整文本，不先裁断可能跨界的本跳 key。
func failureMessage(err error) string {
	if err == nil {
		return ""
	}
	if event, ok := err.(*responsesEventFailure); ok && event.input.code != "" {
		return event.input.message // 同层输入文案已投影；空值也不回退 SDK 错误文本。
	}
	if msg := upstreamErrMsg(upstreamBody(err)); msg != "" {
		return msg
	}
	return err.Error()
}

// rawJSON 非流式原始出栈：按 spec §3.3 状态矩阵归一。
//
//	200            → data 非 nil，code 0
//	201..299、101、3xx 残留、其他非 4xx → code 502（上游协议异常，与流式同口径）
//	>=400          → code 原状态，upBody 为上游错误体（1 MiB 有界）
//	传输错误        → err 非 nil（调用方按 statusOf(err) 归类）
//
// 出口 client 从 sel 上取（`sel.Egress.HTTP()`，快照期已解析好、恒非 nil）——
// 本 helper 是四个非流式面（chat/responses/anthropic/converted）共用的一条出栈，
// 所以出口只在这一个地方交给 aiclient。
//
// decorate 是 request_patch 的出站装饰器（第 8 参，spec §7.1 评审 C1/M1）：四个
// 非流式调用点各自用当次 attempt 的原始 cred 构造闭包并透传到这里；rawJSON 自身
// 不持有 key、不解析 auth 参数。
func (p *Proxy) rawJSON(ctx context.Context, sel *api.Selection, path, authHeader, auth string, body []byte, in http.Header, decorate func(*http.Request)) ([]byte, int, []byte, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, p.cfg.UpstreamTimeout, errGatewayUpstreamTimeout)
	defer cancel()
	resp, err := p.clients.RawPost(ctx, sel.TemplateID, sel.BaseURL, path, authHeader, auth, body, in, sel.Egress.HTTP(), decorate)
	if err != nil {
		// 网关预算到期（UpstreamTimeout 的哨兵）⇒ 错误带标记，pipeline 归类成
		// timeout 而不是 network（§3.1：上游零产出 ≠ 传输层断开）。
		return nil, 0, nil, markGatewayBudget(ctx, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		data, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			return nil, 0, nil, markGatewayBudget(ctx, rerr)
		}
		return data, 0, nil, nil
	case resp.StatusCode >= 400:
		return nil, resp.StatusCode, readUpstreamBody(resp), nil
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, http.StatusBadGateway, nil, nil
	}
}

// The caller closes the upstream before settlement. A deferred fallback covers
// setup/read/write panics, without retrying Close itself or clearing SDK evidence.
type streamBodyOwner struct{ body io.ReadCloser }

func (s *streamBodyOwner) close() {
	if body := s.body; body != nil {
		s.body = nil
		_ = body.Close()
	}
}

// readUpstreamBody 只读取非 200 响应的 body；关闭仍归调用方。
func readUpstreamBody(resp *http.Response) []byte {
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil
	}
	return b
}

// errBodyNotObject 顶层非对象体（仅恶意/畸形输入可达——上游已过 json.Valid
// 硬门与 gjson 类型门，标量/数组根体才落到改写路径）。map 版由 json.Unmarshal
// 报同类错；sjson 对顶层标量整体替换为 {}（不报错）——isJSONObjectRoot 守卫
// 保持旧错误语义（旧版 null 体还会 nil map 赋值 panic，一并修复）。
var errBodyNotObject = errors.New("body must be a JSON object")

// isJSONObjectRoot O(1) 顶层形状检查（首非空白字节）：sjson 对顶层标量整体
// 替换为 {}（非报错），与 map 版 Unmarshal 报错语义分歧；数组根一并按非对象
// 体拒绝（sjson 文案不同，状态同为 400），保持旧错误面。
func isJSONObjectRoot(body []byte) bool {
	for _, b := range body {
		if b > ' ' {
			return b == '{'
		}
	}
	return false // 空/全空白体：json.Valid 已拒绝，防御性 false
}

// 非流本地校验的错误文案（去 SDK 后本地校验只剩这几条；文案与 SDK 时代保持
// 一致，避免客户端按文本分支失效）。
var (
	errBodyModelString = errors.New("model must be a string")
)

// validateNonStreamBody 非流请求的本地校验（原 SDK 反序列化的最小必要面）：
// 根必须是 JSON object、`model` 必须是字符串。
//
// 顶层重复的 `model`/`stream` 不在这里判——那一条在 <b>handleFormat 入口</b>
// 统一拒（caller.go 的 JSON 分支），覆盖流式与非流式、原生与转换；此处再判一遍
// 只会让每请求多扫一份 body。
func validateNonStreamBody(body []byte, validated bool) error {
	if !validated && (!isJSONObjectRoot(body) || gjson.GetBytes(body, "model").Type != gjson.String) {
		return errBodyModelString
	}
	return nil
}

// sensitiveBodyKeys 参与「重复即拒」的顶层键：两者都决定路由或出栈形态，重复
// 出现会让「网关看到的」与「上游执行的」分叉。包级切片而非变参：调用点每请求
// 都跑，变参会把参数切片堆分配（实测 2 allocs/请求）。
var sensitiveBodyKeys = []string{"model", "stream"}

// duplicateTopLevelKey 返回 body 顶层**重复出现**的敏感键名（无重复 → 空串）。
// 前置：json.Valid + 根为 object（handleFormat 已保证）；这里只做单遍字节扫描，
// 复用 strip_scan.go 的字符串/值跳过原语（零分配）。
func duplicateTopLevelKey(body []byte, keys []string) string {
	return scanUniqueTopLevelKeys(body, keys, nil)
}

// scanUniqueTopLevelKeys 同时按需收集原始值切片（不跨帧持有），避免 WS 校验模型再扫一遍。
// keys 至多 64 个（uint64 位图）。只定位顶层字段，不代替入口或 SDK 的 JSON 校验。
func scanUniqueTopLevelKeys(body []byte, keys []string, values [][]byte) string {
	dup, _ := scanTopLevelFields(body, keys, values, nil, false)
	return dup
}

// Only Chat borrows messages. Responses REST selects the BPS identity from
// decoded aliases separately from the literal fields used for affinity.
type ingressHints struct {
	messages []byte
	bps      [2][]byte
	previous previousResponseField
}

// Offsets refer only to the original body. Materialize an owned ID after
// validation and before admission, never retaining the body through a wait.
type previousResponseField struct {
	start, end int
	ambiguous  bool
}

func (f previousResponseField) materialize(body []byte) (string, bool) {
	if f.end == 0 || f.ambiguous {
		return "", f.ambiguous
	}
	return gjson.ParseBytes(body[f.start:f.end]).String(), false
}

type ingressProjection struct {
	vals     *[6][]byte
	bps      *[2][]byte
	previous *previousResponseField
	ws       bool
}

func scanRequestFields(body []byte, format domain.RequestFormat, vals *[6][]byte) (dup string, hints ingressHints) {
	*vals = [6][]byte{}
	fields := ingressProjection{vals: vals, ws: format == domain.FormatOpenAIResponsesWS}
	if fields.ws || format == domain.FormatOpenAIResponses {
		fields.previous = &hints.previous
	}
	if format == domain.FormatOpenAIResponses {
		fields.bps = &hints.bps
	}
	dup, hints.messages = scanTopLevelFields(body, sensitiveBodyKeys, nil, &fields, format == domain.FormatOpenAIChat)
	return dup, hints
}

// Unique keys use decoded names. The six REST fields keep their first literal
// spelling; WS uses decoded names. A repeated predecessor is a routing fact,
// not an entry rejection. Keep scanning for duplicate model and stream.
func scanTopLevelFields(body []byte, keys []string, values [][]byte, fields *ingressProjection, chat bool) (dup string, messages []byte) {
	i := skipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return "", nil
	}
	i++
	// 命中位图而非 map：键表是包级固定小切片（当前 2 个），map 会为「model 存在」
	// 这种常见情况分配 hmap+bucket（实测 2 allocs/请求）。位图零分配。
	var seenMask uint64
	for {
		i = skipSpace(body, i)
		if i >= len(body) {
			return "", nil
		}
		switch body[i] {
		case '}':
			if !chat {
				return "", nil
			}
			return "", messages
		case ',':
			i++
		case '"':
			next := skipJSONString(body, i)
			if next < 0 {
				return "", nil
			}
			j := skipSpace(body, next)
			if j >= len(body) || body[j] != ':' {
				return "", nil
			}
			j = skipSpace(body, j+1)
			if j >= len(body) {
				return "", nil
			}
			valEnd := skipValue(body, j)
			if valEnd < 0 {
				return "", nil
			}
			rawName := body[i:next]
			name := body[i+1 : next-1]
			escaped := bytes.IndexByte(name, '\\') >= 0
			for ki, k := range keys {
				// 普通键按原字节匹配；转义拼写仍按解码后的键比较。
				if escaped {
					if !modelStringEquals(rawName, k) {
						continue
					}
				} else if string(name) != k {
					continue
				}
				bit := uint64(1) << uint(ki)
				if seenMask&bit != 0 {
					return k, nil
				}
				seenMask |= bit
				if ki < len(values) {
					values[ki] = body[j:valEnd]
				}
			}
			i = valEnd
			if fields == nil {
				continue
			}
			if prev := fields.previous; prev != nil && (string(name) == "previous_response_id" || escaped && modelStringEquals(rawName, "previous_response_id")) {
				prev.ambiguous = prev.end != 0 // null and empty count as present
				prev.start, prev.end = j, valEnd
				continue
			}
			if chat && escaped {
				chat = false
			}
			if chat && string(name) == "messages" {
				if messages != nil || body[j] != '[' {
					chat = false
				} else {
					messages = body[j:valEnd]
				}
				continue
			}
			for ki, k := range requestAffinityKeys {
				if escaped {
					decoded := fields.ws || fields.bps != nil && ki >= 4
					if !decoded || !modelStringEquals(rawName, string(k)) {
						continue
					}
				} else if !bytes.Equal(name, k) {
					continue
				}
				if bps := fields.bps; bps != nil && ki >= 4 { // conversation_id / session_id
					if bps[ki-4] != nil {
						// Either logical duplicate invalidates the entire BPS body source.
						*bps = [2][]byte{}
						fields.bps = nil
					} else {
						bps[ki-4] = body[j:valEnd]
					}
					if escaped {
						break // REST affinity and Codex use literal keys only.
					}
				}
				if fields.vals[ki] == nil {
					fields.vals[ki] = body[j:valEnd]
				} else if ki >= 3 { // prompt_cache_key / conversation_id / session_id
					chat = false
				}
				break
			}
		default:
			return "", nil
		}
	}
}

// Only direct text callers use this shortcut. REST's parser preserves some
// escapes, so noncanonical models and standalone calls still read the wire.
func directRequestModel(ctx context.Context, body []byte) (model string, validated bool) {
	if rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); rm != nil && rm.plainModel {
		if d := dispatchFromContext(ctx); d != nil && d.attempt.RequestedModel != "" {
			return d.attempt.RequestedModel, true
		}
	}
	return gjson.GetBytes(body, "model").String(), false
}

// setModel 把原始请求体里的 "model" 字段改写为调度器选定的上游模型名
// （ModelMapping 已应用，见 scheduler.Select 的 Selection.Model）。原始转发
// 必须沿用 SDK 路径 params.Model = sel.Model 的改写语义，否则映射配置在
// 流式请求上失效（迁移发现）。
// 短路守卫（GC 削减）：model 已是目标值（gjson 字符串读取）→ 返回原切片
// 零分配。守卫只对字符串匹配生效；null/数字/缺失/需改写走 sjson 字节级改写
// 路径（单字段 splice，非 map 全文档往返——>2^53 整数精度无损、键序不变、
// 无 HTML 转义，与 WS 面 relayWS 首帧改写同库同风格；sjson 对缺失路径默认
// 补字段，与 map 版本一致。等价性核对见分析报告：sel.Model 非空时 null/数字
// 恒走改写，行为不变）。
func setModel(body []byte, model string) ([]byte, error) {
	return setKnownModel(body, gjson.GetBytes(body, "model").String(), model)
}

func setKnownModel(body []byte, current, model string) ([]byte, error) {
	if current == model {
		return body, nil
	}
	if !isJSONObjectRoot(body) {
		return nil, errBodyNotObject
	}
	return sjson.SetBytes(body, "model", model)
}

// setStreamAndModel 字节级改写 stream 与 model（GC 削减）：两字段各自
// 短路守卫，无需改写的字段保持原字节；任一篇需改写才做 sjson 改写（单字段
// splice，精度/键序/转义保真同 setModel）。sjson 单次调用仅支持单路径，故为
// 两次 SetBytes 调用（stream、model 顶层路径不相交，次序无关，最终字节一致）；
// sjson 对缺失路径默认加字段（stream/model 缺失时行为 = map 版本补字段，一
// 致）。重复键边界：sjson 只改首个出现（map 版本为 last-wins 去重）——因此非流
// 入口用 validateNonStreamBody 直接拒掉顶层重复的 model/stream，不让「首个 vs
// 末个」的语义分歧到达上游（该函数是本函数的调用前置，不是建议）。
func setStreamAndModel(body []byte, stream bool, model string) ([]byte, error) {
	sc := gjson.GetBytes(body, "stream")
	streamOK := (stream && sc.Type == gjson.True) || (!stream && sc.Type == gjson.False)
	if streamOK && gjson.GetBytes(body, "model").String() == model {
		return body, nil
	}
	if !isJSONObjectRoot(body) {
		return nil, errBodyNotObject
	}
	var err error
	if body, err = sjson.SetBytes(body, "stream", stream); err != nil {
		return nil, err
	}
	return sjson.SetBytes(body, "model", model)
}

// credentialFor 从 Selection 取静态通道的凭据值：直读账号 upstream_key。
//
// 两条守卫都保留、且顺序不可换（Valid 在前），因为它们对应两种不同的错，必须
// 可区分、且永不静默把空凭据发给上游：
//   - 表外类型（部署/配置错）：文案 "unsupported credential type %q"，**不**包裹
//     ErrUnsupported——合进下面一条会让"配错"与"路由错"在日志/客户端里同形；
//   - 合法但非静态通道（路由错）：ErrUnsupported 包裹，文本与旧注册表兜底逐字节
//     一致（errors.Is 的调用方不受影响）。
//
// 可达性（诚实口径）：本函数只在 ChannelOf 的 default（静态）分支被调用——caller.go
// 的 switch、caller_responses_ws.go 的 BPS 早退之后、forward_search 的静态透传。
// 因此第二条在正常分流下**不可达**，纯防御契约；第一条形式上可达，但正常流量更早
// 被候选指纹门拒掉（TestProxyCredentialUnknownTypeRejectsNoUpstreamCall 证明上游零
// 请求）。两者都是纵深防御，不是常见路径。
func (p *Proxy) credentialFor(sel *api.Selection) (string, error) {
	if !sel.CredentialType.Valid() {
		return "", fmt.Errorf("unsupported credential type %q", sel.CredentialType)
	}
	if !sel.CredentialType.UsesStaticKey() {
		return "", fmt.Errorf("%w: %q", credential.ErrUnsupported, sel.CredentialType)
	}
	return sel.UpstreamKey, nil
}

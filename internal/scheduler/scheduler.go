// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package scheduler 实现内存优先的账号调度：规则驱动的事件投递（internal/rule
// 引擎——typed Throttle/FailAccount 动作）、选号（执行预编译路由计划：lane 顺序、
// 完整唯一 overflow 尾、reservation reject 不耗 attempt）、并发槽、快照缓存。
// 规格 §5。单实例语义：运行时状态仅存内存。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/loadport"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

var (
	// 三个身份围栏哨兵不在本块：canonical 定义在 internal/identityfence，本包只留
	// 别名（见 candidate_identity.go 的迁移期兼容层与移除条件）。
	// 五条运行期选号哨兵（ErrGroupNotFound 一族）也不在本块，且**本包已不再留别名**：
	// P5 收口删掉了 errors_compat.go，全仓引用一律直指 internal/api/errors.go。
	// ErrEgressNotWired 是**装配违例**（不是运行期故障）：账号绑定了出口代理，
	// 但 Config.Egress 从未注入。装载期由**唯一的出口解析点**（resolveAccountEgress，
	// egress_port.go）直接报错并保留旧快照——绝不静默退化成直连（那会让"配了
	// 代理"的账号从别人的 IP 出栈，且没人知道）。启动期由 main 的 "proxy 表有
	// enabled 条目 + 池未注入 ⇒ fatalf" 兜住（spec §4.7）。
	ErrEgressNotWired = errors.New("scheduler: egress pool not wired but accounts are bound to proxies")
)

type Config struct {
	SyncInterval time.Duration
	QuotaQueue   *QuotaQueue // shared with the ordinary 429 deadline worker
	// RotatePolicy codex 伪装身份轮换策略：会话池开线程与推进用它采样/演进。
	// 零值 = Hi 0（线程不退休）；窗口推进口径（按完成轮数、每窗口随机 span）由 SDK
	// 内部定。类型是**会话池的**（identitypool.Policy）——策略的所有者是池，本包
	// 只把它原样放进 Spec，不解析、不造默认值（默认值同样归池：DefaultPolicy）。
	RotatePolicy identitypool.Policy
	// SlotSessions 槽位会话的共享存储（跨实例持久 session；spec
	// platform-session-sticky-slots §2.1）。由组合根在 `scheduler.New` **之前**用
	// Redis 构造后注入，`buildIdentityPools` 只是把它当**参数**传给
	// `identitypool.Sync/Resize`——不落 `Pool` 字段、不改 `hooks` 契约（Pool 88B /
	// Session 40B golden 不变）。
	//
	// nil = 未装配：池退回"本地随机持久 session"（与 r8 之前逐字等价），后台续期
	// worker 也就无键可续——降级是一条**合法装配**，不是被补齐的缺省。
	SlotSessions identitypool.SlotSessionStore
	// RetireThread 退役账号某线程的空闲 WS 连接（sdkbridge.ClientTable 实现；nil =
	// 未接——测试/未装配形态）。线程退休与重载丢槽的唯一出口。
	//
	// 装配是**先构造组件再注入**：ClientTable 在调度器之前构造，同一个实例也交给
	// codex 适配层（AGENTS.md「禁止事后回填」——不拿闭包回填一个后构造的指针）。
	RetireThread func(accountID int64, threadKey string)
	// ClientResources 传输资源表（sdkbridge.ClientTable 实现；nil = 未接）。
	//
	// 边界就两句话：控制器只问表"现在持有哪些账号"（Accounts），再把算好的
	// **资源指令**交给它执行（ApplyBatch）；表不认识配置、不做差分，控制器也不认识
	// 条目。账号删除的判据（账号全集差分）与"直连恒保留"都在控制器侧。
	ClientResources ClientResources
	// Egress 出口 client 池（spec-proxy-pool §4.3/§4.7）：main 注入与 aiclient
	// Factory **共用同一个** *http.Client 作底座（直连与代理同源，出口差异只在
	// transport 的 Proxy 一项）。
	//
	// 类型是**消费方端口**（EgressPool，见 egress_port.go）：核心路由不再把出口
	// 实现当作自己类型系统的一部分，pkg/egress.Pool 凭结构满足它、实现包零改动。
	//
	// nil = 未装配，它是一条**合法装配**而不是被补齐的缺省：未绑定账号照常走直连
	// （默认传输），已绑定账号则装载期报 ErrEgressNotWired。两种情形都不补池——
	// 补出来的空池会让"没注入"看起来像"注入了"。
	Egress EgressPool
	// StalenessProbe 是 backstop 探针的 tuple 供应商（repo 层实现，
	// 如 GroupRepo.CompileStalenessSnapshot；接口在 compile_backstop.go
	// 定义，赋值即满足，无需命名类型）。构造期传入，nil = 不接线
	// （backstop 保持 fail-safe 全量 reload）。装配后不可变—— probes
	// 不支持运行时替换（换源 = 重建 Scheduler）。
	StalenessProbe stalenessQuerier
}

// ClientResources 是传输资源表的最小面（sdkbridge.ClientTable 实现；接口在本包
// 声明，实现方无需 import 本包）。
//
// 两个方法就是全部契约：读"表里有哪些账号"（供控制器做全集差分），执行一份
// 类型明确的资源指令。表不解释配置，控制器不碰条目。
type ClientResources interface {
	// Accounts 表当前持有的账号 id 快照（控制面读；请求路径不用）。
	Accounts() []int64
	// ApplyBatch 执行一个配置批次的资源指令（批次代号内含单调准入）。
	ApplyBatch(batch domain.ResourceBatch) domain.ResourceApplyStatus
}

// Loader 是调度器的数据源（由 repository 实现）。
type Loader interface {
	LoadGroupsAccounts(ctx context.Context) (map[int64][]*domain.Account, error)
	LoadGroupAccounts(ctx context.Context, groupID int64) ([]*domain.Account, error)
}

// AccountUniverseLoader 是可选的装载能力：与 LoadGroupsAccounts **同一次扫描**，
// 额外交出账号全集（含未编组账号）。全量 reload 用它给配置面回收提供真实账号全集。
// 未实现的装载源（测试替身）退化为「组→账号」折叠出的账号集合——那仍是该装载源
// 手上能看到的全部账号，语义不破。
type AccountUniverseLoader interface {
	LoadGroupsAccountsFull(ctx context.Context) (map[int64][]*domain.Account, []*domain.Account, error)
}

// AccountExtMismatchSource 报告**最近一次装载**中被跳过的损坏账号（模板与
// account_ext 行的 BPS 位不一致）。语义：每次装载覆盖（不累加、不 drain），空
// 装载为空。装载器不实现 ⇒ 无观测，装载语义不变。Loader 接口本身不改。
//
// 元素类型住在 internal/loadport（装载端口的中立契约），不再是 repository 的导出类型：
// "账号被装载器跳过"是装载期跨层观测，控制面读它不该把存储实现拉进 import 图。
type AccountExtMismatchSource interface {
	LastAccountExtMismatches() []loadport.ExtCredentialMismatch
}

// accountExtMismatchLogLimit 每次装载最多逐条打印的错配账号数（其余只由
// LastAccountExtMismatches 的计数体现，避免脏数据刷屏）。
const accountExtMismatchLogLimit = 20

type leaseToken struct {
	acc      *accountSnapshot
	released atomic.Bool
	frozen   *snapshotStatic // K/E 与载荷来自认领时同一片不可变叶；永不回读 acc.static
	quota    *QuotaOrigin    // 与健康判决同一次读取，普通放行共享不可变基准戳
}

// RuntimeInfo 账号运行时视图（管理端展示 + overview 聚合）。Status = 运行时
// 调度状态（active/disabled——disabled 来自 FailAccount/failed_at 装载；临时
// 健康细分状态在 RuntimeHealth，不在此重复）；ErrRate/ErrCount 为运行时观测
// 投影（值由质量统计道供给）；LastUsedAt = 最近一次使用/触碰时刻，nil 表示
// **从未使用**（不渲染成 1970 或零时刻——那是另一种事实）。
type RuntimeInfo struct {
	Status      domain.AccountStatus
	Concurrency int64
	ErrRate     float64
	ErrCount    int
	LastUsedAt  *time.Time
}

type Scheduler struct {
	cfg       Config
	loader    Loader
	rule      *rule.RuleEngine
	log       *logx.Logger
	view      atomic.Pointer[RoutingView]
	gen       atomic.Uint64
	publisher *routingPublisher
	// accounts 账号配置权威（账号全集/当前出口/批次代号/组级基线）。guarded by
	// publisher.mu：只由 reload/组级批的控制面推进，请求路径不读取。routingPublisher
	// 只持 pending/发布状态，不再保存不参与路由的账号影子配置。
	accounts accountRuntime
	// reloadRequired is the sticky retry obligation guarded by publisher.mu:
	// load and probe failures force the next full reload. Only a successful
	// full stage (including the probe, if wired) can clear it. Publishing an
	// older pending stage must not erase a later failure.
	reloadRequired bool
	// Separate numeric inputs: a draining signal must not keep Scheduler alive.
	*clusterInputs
	timeNow   func() time.Time
	startOnce atomic.Bool
	latch     *latch.LatchStore
	health    *RuntimeHealth
	quota     quotaWork // cold-path work only, guarded by health.publishMu
	// slotWarn 槽位会话装配期的限频告警表（1/min/账号；退化账号的一次性告警各一格）。
	// 控制面专用：只在 publisher.mu 内的池构建路径与后台 Touch worker 里写。
	slotWarn slotSessionWarnGate
	// reserveHook is a test-only barrier seam (nil in production) invoked between
	// the concurrency CAS and the state CAS in reserveOnView, letting tests pin
	// that interleaving against FailAccount. Instance-scoped, so it is no longer
	// a package-level mutable global.
	reserveHook func()
	// fingerprintSkips counts MarkResult/failureEvent events dropped because the
	// account's candidate fingerprint could not be computed (missing identity
	// fields). The error used to be swallowed into an identity-less event.
	fingerprintSkips atomic.Uint64
	// ruleEventsSubmitted counts rule events MarkResult actually hands to the rule
	// engine (after the KindOK / disabled / fingerprint short-circuits). Only
	// touched on the submit path, which already pays a channel send, so the
	// request path's no-event case stays unchanged. Read via RuleEventsSubmitted.
	ruleEventsSubmitted atomic.Uint64
	// Compile lane (wiring): serial background compiler feeding the
	// single routingPublisher. Request path never touches these.
	// sources 是 Start 期结构注入的编译双源（nil = 未装配，armed 门
	// no-op）：装配期一次性写入（Start 存入后起循环），此后只读。
	compiler           routeCompiler
	sources            *CompilerSources
	compileCh          chan struct{}
	digester           decisionDigester // compile-lane owned bounded digest + affected-route comparison scratch (serial caller; three 32 KiB sinks reused)
	lastDigest         decisionDigest   // compile-lane owned digest of the published view; zero unless lastDigestSet
	lastDigestSet      bool             // compile-lane owned: lastDigest describes the published view — set only by a whole-stream-guarded publish; a scoped or staged publish unloads it
	lastCompiledStatic *StaticView      // compile-lane owned; digest alone omits static identity
	// v5 event-driven compile lane (single mechanism replacing the
	// unconditional rebuild; owners+lifecycles in compile_event.go):
	scopeCh       chan scopedCompileReq                         // compile-lane-owned, fire-owned payloads
	scopeOverflow atomic.Bool                                   // set on scopeCh drop, consumed per fire
	lastQuality   map[CandidateQualityKey]CandidateQualityInput // compile-lane-owned dynamic baselines
	lastSupport   map[CandidateQualityKey]CandidateQualityInput // immutable projection last applied by the compile lane
	lastBaseline  map[CandidateQualityKey]Counts                // compile-lane-owned incident baseline
	lastPrices    map[string]domain.ResolvedPrices
	lastHints     compileHints // latest successful stage, guarded by publisher.mu; not coverage
	// stalenessProbe supplies the O(1) §4 counter tuple for the backstop;
	// nil = unwired → fail-safe full reload preserves the SLO by construction.
	stalenessProbe func(context.Context) (compileProbeCounts, error)
	fallbackCount  atomic.Uint64
	lastFallback   atomic.Pointer[fallbackReason]
	// skipCount counts no-work fires (fireSkip): the wake's entire input was
	// identical to the last successful compile, so the compile was elided.
	// Distinct from fallbackCount (which counts real FULL recomputes).
	skipCount atomic.Uint64
	// compileDone 监督循环完成信号（Start 存入，Close join——同 runtime-health /
	// conc-sync 停机纪律）；compileOKMs/compileErrMs 编译道新鲜度观测
	//（atomic，Stats 冷路径读；unix-ms，0 = 从未发生）。
	compileDone  atomic.Pointer[<-chan struct{}]
	compileOKMs  atomic.Int64
	compileErrMs atomic.Int64
	// Incident lane (serial compile lane only; expose-only, never forks
	// routing): per-route state machine + evaluation counters (atomics for
	// the Stats cold path; unix-ms, 0 = 从未发生）。
	incidents      *incidentTracker
	incidentActive atomic.Int64
	incidentEvalMs atomic.Int64
	// lastFireMinute tracks the UTC minute of the last compileOnce fire
	// (unix, 0 = never). The sync tick fires the lane when the wall minute
	// advanced without any fire — windowed inputs are a function of M, so a
	// quiet boundary crossing can newly expose settled minutes with no other
	// trigger. Conditional (lane-quiet boundary only) + byte-guarded publish:
	// never an unconditional periodic recompile.
	lastFireMinute atomic.Int64
	// supplierAdmission 供给准入门（spec 2026-10-09 §4.6，I1）：nil = 未装配
	// （功能关闭态）⇒ 全部账号照常调度（G1：关闭态零成本，平台自有不受影响）。
	// 装配后，预留谓词对「带供应商归属的账号」追加一道财务上下文就绪检查；
	// 未就绪 ⇒ 拒绝（不耗 attempt），使该账号暂不入调度。
	supplierAdmission atomic.Pointer[SupplierAdmission]
}

// View returns current RoutingView root (single atomic root; structurally shared StaticView+DecisionView).
func (s *Scheduler) View() *RoutingView { return s.view.Load() }

// ProbeAccount 返回健康探测用的账号快照拷贝（选号门与探测读同一权威视图：
// Template/Ext/revision 齐备；只读拷贝，不暴露发布视图指针）。账号缺失
// （已删/未加载）返回 ok=false——探测侧 fail-closed。
func (s *Scheduler) ProbeAccount(id int64) (*domain.Account, bool) {
	v := s.view.Load()
	if v == nil {
		return nil, false
	}
	snap, ok := v.Account(id)
	if !ok {
		return nil, false
	}
	av := snap.static.Load()
	if av == nil {
		return nil, false
	}
	acc := av.acc
	return &acc, true
}

// New 构造调度器。ruleEngine 必须非 nil（事件投递面；main 在 Start 前显式 Reload）。
// h 为运行时健康投影（构造注入，无 Set* 回填）：nil 允许——无健康面场景
// （测试/纯选号）refill 热路径经 s.health != nil 守卫跳过健康门。
// latch/hub 为锁存一等组件（main 拥有、构造出借，无回填）：latch nil 则自建
// （保测试兼容）；hub 非 nil 即在 New 内订阅 onRuleFailure（首个 MarkResult
// 前完成——装配序保证），nil = 不订阅（无规则摘除面的纯选号测试）。
// cfg.StalenessProbe 为空保持探针解线（backstop fail-safe 全量 reload）。
// cfg.Egress 为 nil 是**合法装配**（未接出口，见 Config.Egress）：未绑定账号照常
// 直连，绑定账号则在装载期成为装配违例（ErrEgressNotWired）。**"没注入"不再被补成
// 一个空池**——补池会让装配缺失看起来像装配完成。快照的 egress 字段仍**恒非 nil**：
// 解析器（resolveAccountEgress）要么给出 client、要么让整次装载失败，热路径因此不需要
// 任何 nil 判断。
func New(cfg Config, loader Loader, ruleEngine *rule.RuleEngine, h *RuntimeHealth, log *logx.Logger, latchStore *latch.LatchStore, hub *latch.Hub) *Scheduler {
	if latchStore == nil {
		latchStore = latch.NewLatchStore()
	}
	s := &Scheduler{
		clusterInputs: new(clusterInputs),
		accounts:      accountRuntime{managedBPS: cfg.ClientResources != nil},
		cfg:           cfg,
		loader:        loader,
		rule:          ruleEngine,
		health:        h,
		log:           log,
		timeNow:       time.Now,
		latch:         latchStore,
		compiler:      NewRoutingCompiler(),
		compileCh:     make(chan struct{}, 1),
		scopeCh:       make(chan scopedCompileReq, scopeChCap),
		incidents:     newIncidentTracker(),
	}
	if hub != nil {
		hub.Subscribe(s.onRuleFailure)
	}
	s.publisher = newRoutingPublisher(s)
	if cfg.StalenessProbe != nil {
		q := cfg.StalenessProbe
		s.stalenessProbe = func(ctx context.Context) (compileProbeCounts, error) {
			snap, err := q.CompileStalenessSnapshot(ctx)
			if err != nil {
				return compileProbeCounts{}, err
			}
			return snapshotToProbeCounts(snap), nil
		}
	}
	return s
}

// Name 满足 worker.Worker 契约（Global Constraints）。
func (s *Scheduler) Name() string { return "scheduler" }

// Start 启动定时同步；编译源是 Start 期依赖（结构注入）：src 非 nil 即武装
// 编译道（reload/分钟边界/质量/价格触发经 armed 门放行），nil = 未装配
// （触发 no-op，绝不发布编译视图）。重复 Start 幂等（返回错误）。
func (s *Scheduler) Start(ctx context.Context, src *CompilerSources) error {
	if !s.startOnce.CompareAndSwap(false, true) {
		return fmt.Errorf("scheduler: already started")
	}
	s.sources = src
	worker.GoLoop(ctx, "scheduler-sync", s.log, s.syncLoop)
	compileDone := worker.GoLoop(ctx, "scheduler-compile", s.log, s.compileLoop)
	s.compileDone.Store(&compileDone)
	return nil
}

// Close join 编译道循环（限时，同 conc-sync/runtime-health 停机纪律——Close
// 后不再有编译发布）；幂等，满足 worker.Worker 契约。循环本身随 Start 的 ctx
// 取消而退出。
func (s *Scheduler) Close(ctx context.Context) error {
	if d := s.compileDone.Load(); d != nil {
		select {
		case <-*d:
		case <-ctx.Done():
			s.log.Warn("scheduler close timeout, compile loop still running")
		}
	}
	return nil
}

func (s *Scheduler) syncLoop(ctx context.Context) {
	t := time.NewTicker(s.cfg.SyncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// the tick is a staleness backstop (O(1) probe, full work
			// only on mismatch). The unconditional reload-on-every-tick
			// default path is DELETED outright.
			s.backstopTick(ctx)
			// Windowed inputs are a function of M: a lane-quiet boundary
			// crossing can newly expose settled minutes with no other
			// trigger, so the tick fires the lane then (conditional +
			// byte-guarded, never periodic-unconditional).
			s.fireOnMinuteAdvance()
		}
	}
}

// fireOnMinuteAdvance signals the compile lane when the UTC minute advanced
// since the last compileOnce fire. Busy lanes never trip it (every fire
// restamps); quiet lanes fire at most once per boundary. Pre-arming it is a
// no-op via RequestCompile's armed gate.
func (s *Scheduler) fireOnMinuteAdvance() {
	m := s.timeNow().UTC().Truncate(time.Minute).Unix()
	if m <= s.lastFireMinute.Load() {
		return
	}
	s.RequestCompile()
}

// reload 全量重建快照（启动/定时/InvalidateAll）— single publisher.
// Serializes ownership before DB load so Reload cannot overwrite InvalidateGroup;
// the new static root is built from the newest staged-or-published root and
// staged as pending — the published pair is never paired with a stale
// decision (atomic publication: the compile lane publishes the matched pair).
//
// 锁内只收集传输资源回收动作（线程退役 / 账号移除），**解锁后**才执行：那些动作
// 会 terminate SDK 的 WS 连接，可能在写闸上等待，不能把 publisher.mu 拖进去。
func (s *Scheduler) reload(ctx context.Context) error {
	var err error
	s.withPublisherLock(func(reclaim *poolReclaim) {
		err = s.reloadLocked(ctx, reclaim, s.sampleCompileProbe(ctx))
	})
	return err
}

// withPublisherLock 在持 publisher.mu 的临界区里跑 fn，**解锁后**再执行本批收集到
// 的锁外副作用（terminate/Close 可能在 socket 写闸上等待）。defer 解锁保留
// panic 语义——不能为了"锁外执行"把锁交给每个调用点自己保管。
func (s *Scheduler) withPublisherLock(fn func(*poolReclaim)) {
	reclaim := s.newReclaim()
	func() {
		s.publisher.mu.Lock()
		defer s.publisher.mu.Unlock()
		fn(reclaim)
	}()
	reclaim.run()
}

// newReclaim 本次重载的锁外副作用批次（出口取自构造期注入的两个能力）。账号删除
// 没有独立出口：它随账号资源指令（accountConfig.batch）一起应用（共享同一 gen 准入）。
func (s *Scheduler) newReclaim() *poolReclaim {
	r := &poolReclaim{retire: s.cfg.RetireThread, sched: s}
	if s.cfg.ClientResources != nil {
		r.apply = s.cfg.ClientResources.ApplyBatch
	}
	return r
}

// clientAccounts 传输资源表当前持有的账号 id 快照（配置权威做全集差分用）。
// 未装配 ⇒ nil（没有需要差分的资源）。调用方在 publisher.mu 内调用：表锁在
// publisher.mu 之内是单向的（表从不回调调度器），不存在反向等待。
func (s *Scheduler) clientAccounts() []int64 {
	if s.cfg.ClientResources == nil {
		return nil
	}
	return s.cfg.ClientResources.Accounts()
}

// loadGroupsAccountsFull 全量装载并尽量给出**账号全集**：实现了 AccountUniverseLoader
// 的数据源在同一次扫描里额外交出未编组账号；否则 all == nil，退化为「组→账号」折叠
// 集合（账号全集只覆盖组内账号——测试替身形态，语义不破）。
func (s *Scheduler) loadGroupsAccountsFull(ctx context.Context) (map[int64][]*domain.Account, []*domain.Account, error) {
	if l, ok := s.loader.(AccountUniverseLoader); ok {
		return l.LoadGroupsAccountsFull(ctx)
	}
	m, err := s.loader.LoadGroupsAccounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	return m, nil, nil
}

// reloadLocked is reload's body without taking publisher.mu; the caller must
// hold it. Shared by the public reload and the backstop tick (which takes the
// lock once to both decide and rebuild — a tick must NEVER call the locking
// reload while already holding the lock). The failure obligation is closed
// HERE, at the single error source: a full-loader failure sets the sticky
// reloadRequired before returning, so every caller (public reload / backstop
// tick) is naturally closed and no caller has to re-mark. A successful full
// loader + full stage clears the obligation unless its pre-load probe failed.
func (s *Scheduler) reloadLocked(ctx context.Context, reclaim *poolReclaim, sample *compileProbeCounts) error {
	// A full account scan can retire only quota identities already observed
	// before that scan. A peer's subsequent record must win the Redis CAS.
	var quotaBefore *healthView
	if s.health != nil {
		quotaBefore = s.health.view.Load()
	}
	m, all, err := s.loadGroupsAccountsFull(ctx)
	if err != nil {
		// Any full-load failure → sticky retry obligation (r8 §2 T1). Because
		// the obligation lives at this single source, a caller must never rely
		// on re-marking it; only a later successful full load+stage clears it.
		s.reloadRequired = true
		return err
	}
	if !s.consistentAccountInputs(nil, m, all) {
		s.reloadRequired = true
		return errors.New("inconsistent scheduler account snapshot")
	}
	var oldByID map[int64]*accountSnapshot
	var prevReg *identitypool.Registry
	if base := s.publisher.targetLocked(); base != nil {
		oldByID, prevReg = base.byID, base.identityPools
	}
	// 装载侧审计：非法传输值在这里留 WARN（每模板一条），值本身原样带进快照，
	// 归一留给 domain 的 Key()/Name()。必须在装配前跑，且不在热路径上。
	s.warnDirtyCodexTransports(m)
	// 装载侧审计：BPS 位错配的账号已被装载器跳过（账号级隔离，装载仍成功）。
	// 只记 ERROR，不因非空拒绝发布（spec J5）。
	s.logAccountExtMismatches()
	// 本次重载作用域的模板摘要表：一次 reload 一张，贯穿下面的 buildSnapshots。
	// 下一次重载从 DB 读回的是新 ent 行 → 新 domain 模板对象 → 新表项，故模板
	// 内容的改动必然重算（跨 reload 复用同一张表会让摘要陈旧，见类型注释）。
	digests := newTemplateDigestCache()
	statuses := pendingRuntimeStatuses(m, oldByID)
	groups, byID, err := s.accounts.buildSnapshots(m, oldByID, s.cfg.Egress, digests)
	if err != nil {
		// 出口解析失败 = 装配违例（见 resolveAccountEgress）：此时快照只能给出直连出口，
		// 等于静默改道。直接报错并保留旧快照；**不**置 reloadRequired（重试不会让
		// 装配回来，粘性重试只是空转；启动期由 main 的 fatalf 兜住）。
		s.log.Warn("reload aborted; keeping previous snapshot", logx.Error(err))
		return err
	}
	// 账号配置快照（账号全集 → 当前出口 + 资源指令）：一次算好，两级资源共用。
	// **紧跟 buildSnapshots**：它是第二条会因装配违例而失败的出口解析路径（账号
	// 全集含未编组账号，buildSnapshots 看不到它们），必须排在任何"锁外副作用收集"
	// 之前——withPublisherLock 无条件执行收集到的 reclaim，半收集的退役动作属于一份
	// 不会发布的配置。
	cfg, err := s.accounts.fullLocked(byID, all, s.cfg.Egress, s.clientAccounts())
	if err != nil {
		s.log.Warn("reload aborted; keeping previous snapshot", logx.Error(err))
		return err
	}
	// codex 槽位池：与静态叶**同一发布点**（sv.identityPools）——门禁读的
	// MaxConcurrency（byID 叶）与 request 认领的池 K 恒同源，杜绝「门禁上限
	// 已变、池仍旧」的双发布路径。按当前账号集与容量重建注册表
	// （copy-modify-store）：同一资源内未变（容量/安装 ID/策略）复用旧池——保留在途
	// busy 与槽身份，无关重载不重置会话；容量变化才按位次迁移旧槽状态；
	// 删除的账号其池随注册表替换自然 GC。仅 codex 凭据建池。
	// 池构建的 store 预算：**一个 publisher.mu 临界区只派生一个**（§2.1）。本函数的
	// ctx 来自调用方（公共 reload / backstop 都可能是 Background），无期限时在这里派生
	// 一次 batchStageTimeout：一次 Redis 停摆最多把锁占满一个阶段预算，而不是无界。
	poolCtx, cancelPool := slotBuildCtx(ctx)
	pools := s.buildIdentityPools(poolCtx, byID, oldByID, prevReg, reclaim)
	cancelPool()
	identitypool.CollectRetiredPools(prevReg, pools, reclaim.retireSink())
	dispatch := s.beginDispatch(all)
	sv := newStaticView(groups, byID, pools, &dispatch)
	receivers := s.acceptDispatch(sv, all, quotaBefore, dispatch)
	statuses.apply(byID)
	if s.latch != nil {
		for id, as := range byID {
			av := as.static.Load()
			if av == nil || !as.permit.open() {
				continue
			}
			fp, err := candidateFingerprint(&av.acc)
			if err != nil {
				continue
			}
			// 指纹变更 = 新候选人 ⇒ 清旧锁存。K 变更**无需**写侧动作：读侧
			// IsLatched 比 (指纹, K)，旧代际条目天然不匹配。
			s.latch.ClearIfFingerprintChanged(id, fp)
		}
		// Bound accounts are cleared on actual departure in acceptDispatch,
		// not on losing the last route or a partial loader's missing row.
		for id, old := range oldByID {
			if byID[id] == nil && old.permit.open() && s.accounts.dispatch[id].permit == nil {
				s.latch.Clear(id)
			}
		}
	}
	// A peer may already have suspended the new K. Only explicit recovery
	// clears an account; retire observed old-K ordinary rows by exact CAS.
	if quotaBefore != nil && oldByID != nil {
		var oldRows []healthEntry
		for key, row := range quotaBefore.entries {
			as, old := byID[key.AccountID], oldByID[key.AccountID]
			if row.State == StateReady || row.epoch != quotaBefore.epoch || as == nil || old == nil || !as.permit.open() {
				continue
			}
			av, oldAv := as.static.Load(), old.static.Load()
			if oldAv.acc.IdentityRevision == key.IdentityRevision && av.acc.IdentityRevision > key.IdentityRevision {
				oldRows = append(oldRows, healthEntry{Key: key, Generation: row.Generation})
			}
		}
		if len(oldRows) != 0 {
			reclaim.clearHealth = func() {
				ctx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				for _, row := range oldRows {
					if _, err := s.health.MarkReady(ctx, row.Key, row.Generation, 0); err != nil {
						s.log.Warn("health clear on identity revision advance failed", logx.Int64("account_id", row.Key.AccountID), logx.Error(err))
					}
				}
			}
		}
	}
	if sample != nil {
		sv.coverage = accountSetCoverage{revision: sample.setRev, valid: true}
		s.lastHints = sample.compileHints
	}
	s.publisher.requireWhole = true
	s.publisher.stageLocked(sv, &cfg, receivers)
	// 出口 client 回收（spec §8 失效矩阵）：新快照成为唯一活跃根之后，池里不再被
	// **账号配置**引用的规格 client 摘出注册表。输入与传输资源表的配置批次是同一份
	// 快照（账号全集）——两级资源同口径。关闭动作进 reclaim（**锁外**执行）：
	// CloseIdleConnections 会等在途连接收尾，留在 publisher.mu 里会拖住整条控制面。
	if len(s.accounts.draining) == 0 {
		reclaim.egress = s.pruneEgress(cfg.batch)
	}
	// 传输资源（条目 + client 桶）的配置面回收：同一份快照（账号全集 → 当前出口）
	// 交给 ClientTable；执行在锁外（reclaim.run）——terminate 可能在 socket 写闸上等待。
	reclaim.config = &cfg
	// a full staging covers every route — the lane takes the
	// full-fidelity fallback. Scope-first, then wake.
	s.enqueueCompileScope(nil, nil, scopeCauseFullStage)
	s.RequestCompile()
	s.reloadRequired = s.stalenessProbe != nil && sample == nil
	return nil
}

func (s *Scheduler) TryLatch(accountID int64, fingerprint string, identityRevision int64) bool {
	if s.latch == nil {
		return false
	}
	return s.latch.TryAcquire(accountID, fingerprint, identityRevision)
}

func (s *Scheduler) IsLatched(accountID int64) bool {
	if s.latch == nil {
		return false
	}
	v := s.view.Load()
	if v == nil {
		return s.latch.IsLatched(accountID, "", 0)
	}
	if as, ok := v.Account(accountID); ok {
		av := as.static.Load()
		if av == nil {
			return false
		}
		fp, err := candidateFingerprint(&av.acc)
		if err != nil {
			return false
		}
		return s.latch.IsLatched(accountID, fp, av.acc.IdentityRevision)
	}
	return s.latch.IsLatched(accountID, "", 0)
}

func (s *Scheduler) LatchStore() *latch.LatchStore { return s.latch }

// EgressWired 报告出口 client 池是否**由外部显式注入**（Config.Egress != nil）。
// 只给启动期装配门用（main：代理表里有启用条目而这里 false ⇒ fatalf，spec §4.7）：
// 装配缺失要在一开始就炸，而不是等到第一个请求悄悄按直连出栈。
//
// 判据直接读 cfg：池不再被 New 补齐，所以"注入了没有"与"字段是不是 nil"是同一件
// 事——不存在第二个需要同步的布尔。
func (s *Scheduler) EgressWired() bool { return s.cfg.Egress != nil }

// runtimeStatusFor 从可持久生命周期字段推导账号装载时的运行时初始状态：
// failed_at 置位 = 运行时 disabled（SDK/rule 判死的持久事实；恢复唯一入口
// /recover 清 failed_at + revision +1，重载即回 active）。持久 status 列已
// 随 cutover 删除——运行时状态机不再从 DB 镜像复活。
func runtimeStatusFor(a *domain.Account) domain.AccountStatus {
	if a.FailedAt != nil {
		return domain.StatusDisabled
	}
	return domain.StatusActive
}

type statusUpdate struct {
	before *accState
	status domain.AccountStatus
}

type runtimeStatuses map[int64]statusUpdate

// Only newly loaded rows may update a shared runtime. A reused leaf can still
// carry the old FailedAt; an untouched leaf may have a local failure. Capture
// transitions before assembly, but apply none until the whole batch is valid.
func pendingRuntimeStatuses(groups map[int64][]*domain.Account, oldByID map[int64]*accountSnapshot) runtimeStatuses {
	var changes runtimeStatuses
	for _, rows := range groups {
		for _, row := range rows {
			old := oldByID[row.ID]
			if old == nil {
				continue // fresh runtime initialized by buildSnapshots
			}
			before, status := old.runtime.state.Load(), runtimeStatusFor(row)
			if before != nil && before.status != status {
				if changes == nil {
					changes = make(runtimeStatuses)
				}
				changes[row.ID] = statusUpdate{before, status}
			}
		}
	}
	return changes
}

func (changes runtimeStatuses) apply(byID map[int64]*accountSnapshot) {
	for id, update := range changes {
		a := byID[id]
		if a == nil || update.status == domain.StatusActive && !a.permit.open() {
			continue // a weaker identity cannot recover the shared runtime
		}
		next := *update.before
		next.status = update.status
		// A newer in-memory FailAccount during assembly wins.
		a.runtime.state.CompareAndSwap(update.before, &next)
	}
}

// 叶复用的判据 = staticKeyOf(old) == staticKeyOf(new)，即「叶上被消费的事实是否变了」。
//
// 这里曾有一个候选设计：让叶对象身份**永久稳定**、只原子换 static 指针。已证伪——
// 在途计划的有效性检查（attempt_plan_exec.go:hasStaticChange 取当前叶计划摘要）
// 必须能区分「决策输入变了」与「只是载荷变了」：前者跳过该账号，后者继续
// 预留（spec §5.7(b)「态 2」）。若叶指针永不改变，任何 generation 变化都直接
// ErrAttemptsExhausted（attempt_plan_reservation.go 的预留拒绝）⇒ 在途 plan **永不能续跑**，
// 比「不复用」更糟。故叶身份必须随「消费面是否变化」而动。
//
// 由此 staticKey 的字段集判据是「消费面 ⊆ 键字段集」：**凡从叶消费的事实
// 都必须入键**，凭据值（含 OAuth token）亦然——否则凭据轮转后键判等、复用旧叶、
// 上游用旧令牌（实测 TestInvalidateAccountReloadsExt）。而「token 刷新不该作废
// 在途计划」由 planKey 承担：**两件事不共用一个比较**。

// logAccountExtMismatches 报告最近一次装载中被跳过的损坏账号（前 N 条，
// 带 account_id 与两侧类型）。装载器未实现观测接口 ⇒ 静默跳过。
func (s *Scheduler) logAccountExtMismatches() {
	if s == nil || s.log == nil {
		return
	}
	src, ok := s.loader.(AccountExtMismatchSource)
	if !ok {
		return
	}
	rows := src.LastAccountExtMismatches()
	for i, row := range rows {
		if i >= accountExtMismatchLogLimit {
			break
		}
		s.log.Error("account skipped: account_ext credential type mismatches its template",
			logx.Int64("account_id", row.AccountID),
			logx.String("template_type", string(row.TemplateType)),
			logx.String("ext_type", string(row.ExtType)))
	}
}

// warnDirtyCodexTransports 是模板级 codex responses 传输开关的**装载侧审计面**
// （spec §5「脏值」）：写面 400 挡住非法值，但 DB 直改/导入绕过写面时值仍会
// 落进快照。归一只在 domain.CodexResponsesTransport 的 Key()/Name() 里发生
// （"" → 默认面 http）；这里不归一、不改变任何返回值，只留一条可追溯的 WARN
// （template_id + **原值**），否则"配置写成 WS、实际走 http"在日志里没有任何痕迹。
//
// 每轮 reload 每个 template_id 最多一条：一个模板可能挂很多账号，按账号刷屏
// 只会把这个审计信号稀释掉。日志器可能为 nil（测试装配）⇒ 显式守卫。
//
// 调用点在 reloadLocked 的装配循环里（**不在**热路径上）：判据读装载器原值
// （a.Template），不读快照，也不经过任何归一。
func (s *Scheduler) warnDirtyCodexTransports(accounts map[int64][]*domain.Account) {
	if s == nil || s.log == nil {
		return
	}
	seen := make(map[int64]struct{}, len(accounts))
	for _, accs := range accounts {
		for _, a := range accs {
			tpl := a.Template
			// 判据是**静态通道**（不是 codex/bps 两个谓词的合取）：它只问"这条模板
			// 会不会被 codex responses 传输开关影响"，即"是不是 Responses-SDK 凭据"。
			//
			// 必须写成 ChannelOf(t)==ChannelStaticKey（等价写法：取反的「Responses-SDK
			// 凭据」能力判定），
			// **不许**写成 !tpl.CredentialType.UsesStaticKey()：UsesStaticKey 带 `ok &&`
			// 守卫，表外类型（未设 credential_type 的历史行/手工夹具）返回 false，于是
			// !UsesStaticKey() 把表外模板判成"非静态"⇒ 多报一条 WARN（并且对表内静态
			// 类型也整体反过来）。而 ChannelOf 的零值正是 ChannelStaticKey：表外类型落回
			// "静态"这一侧，与改前的双通道谓词合取（「非 codex 且非 bps」，两者在表外
			// 均为 false）逐字节等价。守它的是
			// TestWarnDirtyCodexTransportsOncePerTemplate 里 credential_type 留空的夹具。
			if tpl == nil || credential.ChannelOf(tpl.CredentialType) == credential.ChannelStaticKey || tpl.CodexResponsesTransport.Valid() {
				continue
			}
			if _, dup := seen[tpl.ID]; dup {
				continue
			}
			seen[tpl.ID] = struct{}{}
			s.log.Warn("invalid codex responses transport; falling back to the default",
				logx.Int64("template_id", tpl.ID),
				logx.String("value", string(tpl.CodexResponsesTransport)))
		}
	}
}

// buildSnapshots 构建全量快照：**每账号一个共享实例**——多组账号在多个组
// 快照中引用同一实例（评审实证修复）。发布后 leaves never mutate；
// 变更账号分配全新 immutable leaf，共享 separate runtime/concurrency state，
// old root stable。oldByID 来自旧 StaticView 的 byID（持 publisher.mu 读取安全）。
//
// pool 是出口 client 池（**可为 nil**：未接出口是合法装配）：规格解析经
// resolveAccountEgress（**唯一解析点**）完成——快照上存的是解析好的 `*egressapi.Client`，
// 热路径只读指针。解析失败（绑定账号 + 池未注入）返回 ErrEgressNotWired 而不是
// nil ——**没有**"给个 nil 当直连"的分支。仍保持包级函数（不为了 pool 改成方法）：
// 复用/发布的调用面太多，改接收者等于改一片。
//
// digests 是**调用方作用域**的模板摘要表（可为 nil = 逐次计算）：reloadLocked
// 一次重载建一张，invalidateGroupsLocked 一个批次建一张并贯穿该批所有组——
// 缓存生命周期由调用方决定，本函数既不建也不清（在函数内建等于"每组一次"，
// 批量路径上同一个模板会被重复派生 G 次）。
func (r *accountRuntime) buildSnapshots(m map[int64][]*domain.Account, oldByID map[int64]*accountSnapshot, pool EgressPool, digests *templateDigestCache) (map[int64]*groupSnapshot, map[int64]*accountSnapshot, error) {
	// First pass: collect per-account group membership and latest Account object.
	type accInfo struct {
		acc      *domain.Account
		groupIDs []int64
	}
	infoMap := make(map[int64]*accInfo)
	for gid, accs := range m {
		for _, a := range accs {
			if inf, ok := infoMap[a.ID]; ok {
				inf.groupIDs = append(inf.groupIDs, gid)
			} else {
				infoMap[a.ID] = &accInfo{acc: a, groupIDs: []int64{gid}}
			}
		}
	}
	byID := make(map[int64]*accountSnapshot, len(infoMap))
	templates := make(templateComparisons)
	for id, inf := range infoMap {
		a := inf.acc
		// gid 必须是**确定性**派生：它随快照进入事件投递归组与规则事件
		// （事件构造处 groupIDPtr(av.eventGID())）。此前取「首个出现组」=
		// map 迭代序首元素，同一份 DB 数据在不同进程/不同重载下可得不同
		// gid —— 组归属是静态事实，不得有这种自由度。多组账号取最小
		// 组 ID（min 与迭代序无关，且与组集合一一对应）。
		// 入快照的账号 max_concurrency 由写面保证 ≥1（创建默认 + 校验拒绝），
		// 故此处不对**下界**静默钳制——落库的 0/负值应显形而非被快照掩盖。
		// 但对 codex 账号必须有**上界**：其 max_concurrency 同时是槽位池容量 K，
		// 而 reload 持 publisher.mu 按 K 同步分配 K 个 UUID（写面只校验 ≥1，
		// tools/loadtest 曾配 100000）。钳在 acc 上使门禁与池 K 读同一份值，恒同源。
		acc := *a
		if acc.Template != nil && credential.ChannelOf(acc.Template.CredentialType) == credential.ChannelCodex && acc.MaxConcurrency > identitypool.MaxSlots {
			acc.MaxConcurrency = identitypool.MaxSlots
		}
		// 出口解析：**只在这里发生一次**（快照期，非热路径）。未绑定 = 直连
		// 单例；已绑定 = 按规格摘要取/建（同规格跨重载复用同一 client）。
		// 解析器要么给出非 nil client、要么报装配违例 ⇒ 热路径无需任何 nil 判断。
		eg, err := resolveAccountEgress(pool, &acc)
		if err != nil {
			return nil, nil, err
		}
		member := r.memberFor(id, &eg)
		av := newSnapshotStatic(acc, a.Template, inf.groupIDs, eg, digests)
		if old, exists := oldByID[id]; exists {
			oldAv := old.static.Load()
			// 静态事实比较经 staticKeyOf（值类型，`==` 算子）——此前的
			// 手写布尔链含 `oldAv.tpl == av.tpl` 与 `oldAv.acc.Ext == av.Ext`
			// 两处**指针比较**：tpl/Ext 每次重载都新建对象，地址恒不等，
			// 故整条链恒假 ⇒ 复用分支从不命中，静态字段列表整体成为惰性
			// 装饰。staticKeyOf 把切片/映射/指针事实一律折叠为规范序摘要，
			// 结构上杜绝该缺陷（守卫见 static_key_test.go）。
			//
			// The resource key is deliberately outside planKey and payloadKey.
			capacity := old.capacity
			if key := accountResource(av.acc.ID, av.tpl, av.acc.Ext); capacity.key != key {
				capacity = &accountCapacity{key: key}
			}
			// Retained groups are checked against their source template. Even
			// metadata-only changes must settle on an authoritative refresh.
			sameStatic := capacity == old.capacity && oldAv != nil && staticKeyOf(oldAv) == staticKeyOf(av) && templates.equal(oldAv.tpl, av.tpl)
			if sameStatic && old.member == member && (!eg.bps || member != nil || eg.sameClients(oldAv.accountEgress())) {
				byID[id] = old
				continue
			}
			as := &accountSnapshot{accountID: av.acc.ID, runtime: old.runtime, capacity: capacity, permit: old.permit, member: member}
			as.static.Store(av)
			byID[id] = as
		} else {
			st := &accState{status: runtimeStatusFor(a)}
			as := newAccountSnapshot(av, st)
			as.member = member
			byID[id] = as
		}
	}
	groups := make(map[int64]*groupSnapshot, len(m))
	for gid, accs := range m {
		gs := &groupSnapshot{}
		for _, a := range accs {
			as := byID[a.ID]
			gs.accounts = append(gs.accounts, as)
		}
		gs.routes = buildRoutes(gs.accounts)
		groups[gid] = gs
	}
	return groups, byID, nil
}

// tplRouteFactsKey 是 buildRoutes 的去重键：**模板侧路由事实**的投影。
//
// 为什么不是整枚 planKey：planKey 里还有 accountID / 凭据摘要（factsDigest，
// 凭据原文已从键里去掉）/ proxyDigest / identityRevision / baseURL … 等**账号侧**
// 字段——拿整枚 key 当去重键等于按账号去重，恰好是这个单元要消灭的东西。
// 为什么不是 `*domain.Template` 指针：生产上每个账号各有一份独立模板
// （repository/mapping.go 的 toDomainAccount 逐账号 toDomainTemplate，ent 的
// eager-load 不按 ID 共享指针）⇒ 指针去重在生产恒不命中。
// 为什么不是 tpl.ID：夹具 tplWith 不带 ID（ID=0），同组两份 ID=0 但内容不同的模板
// 会被错误合并 ⇒ 丢桶。本键不依赖 ID，这个坑自动消失。
//
// 5 个维度直接取 newSnapshotStatic 构造期算好的 planKey 投影，**零额外哈希**。
// 它们覆盖 buildRoutes 读到的全部模板字段——"拍到今天"这件事由
// static_read_closure_test.go 的两条形状门禁机械保证（模板读点 ⊆ 白名单 6 条、
// `$S.key.*` 读点恰好这 5 条）：谁给 buildRoutes 加第 7 个模板读点，门禁立刻红，
// 逼他回答"去重键要不要同步"。粒度代价（已知且接受）：modelMappingKey 是 mapping
// 键集的**保守超集**（含 MappedModel/Mode），两个键集相同、目标不同的模板不会被
// 合并——那是"少去重"，不换来任何正确性风险。
type tplRouteFactsKey struct {
	credType         credential.Type
	modelsDigest     [32]byte
	formatModelsKey  [32]byte
	supportedFormats [32]byte
	modelMappingKey  [32]byte
}

// buildRoutes 生成 (format, model) 桶键集：格式硬过滤（FormatSupports）与模型硬
// 白名单（Serves）读的都是**模板级**静态事实，与账号身份无关 —— 故按模板事实算一次，
// 而不是按 (模型 × 格式 × 账号) 重算。桶键集是编译车道的枚举域（编译器经
// fullCandidateUnion 重算候选，不消费序列）。
//
// 等价契约（旧实现逐账号重算的精确语义；化石对照与差分锚点见
// build_routes_equiv_test.go）：
//
//	route(f, m) 存在  ⟺  ∃ 模板 t: t.FormatSupports(f, m) ∧ (t.Serves(m) ∨ ¬t.HasModelSpace())
//	route(f, "") 存在  ⟺  ∃ 模板 t: tplSupportsFormat(t, f) ∧ ¬t.HasModelSpace()
//
// 三个推论给出下面的三段式（每一段都被形状用例钉住）：
//   - (A) 对模板**自己的**模型空间（Models ∪ ⋃FormatModels[*] ∪ keys(ModelMapping)）
//     逐**成员**判定：任何 m ∈ 该空间 ⇒ Serves(m) 恒真，故"白名单贡献"就是"遍历该
//     空间"，无需再调 Serves；FormatModels[f] 已配置时只遍历它（其元素必然 Serves 真，
//     其余模型被 FormatSupports 拒掉）。
//   - (B) ¬HasModelSpace ⇒ FormatModels 空 ⇒ FormatSupports(f,m) ≡ tplSupportsFormat(t,f)，
//     与 m 无关 ⇒ 全模型账号在该格式上贡献的是**全组模型并集 × {f}** 加默认桶 (f,"")，
//     两者同源（blanket[f]）。展开必须放在"累计完全组"之后：就地展开只会拿到当时
//     已见模板的模型集，漏掉后排模板（形状 4/5 的正反序就是钉这个的）。
//   - (C) 键集只依赖模板事实 ⇒ 同事实模板可去重（生产上每账号一份独立指针）⇒
//     成本从 O(账号 × 模板事实) 降到 O(去重模板 × 模板事实)。
//
// 分桶语义（模板模型硬白名单）：
//   - Serves(model) 命中 → tier1（不变）；
//   - 未命中 + 模板有模型空间（Models/FormatModels/ModelMapping 任一非空 =
//     白名单账号）→ 跳过（不建路由 → Select 404，不再 tier2 兜底转发）；
//   - 未命中 + 无模型空间（全模型账号）→ tier2（兜底保留）。
//
// 边界：仅配置 format_models/mapping、Models 空的账号同样归白名单账号——其
// 未列模型的格式（FormatModels 未覆盖但 supported_formats 含）上不建任何路由
// → 404（旧行为该格式全模型 tier2 转发，随白名单语义收窄）。
//
// mapping 交互：白名单只查请求模型（mapping key 即白名单别名，∈ Serves 空间），
// 映射目标（上游模型名）不复查（选号内映射）。
//
// 纯函数（输入 accs，输出 map）：不加缓存、不加锁、不跨 reload 复用。迭代顺序不
// 影响结果（map 内容相同；编译期 sortedRouteKeys 负责排序）。
func buildRoutes(accs []*accountSnapshot) map[routeKey]*route {
	routes := make(map[routeKey]*route)
	formats := domain.RoutableFormats()
	// 三个 map 都**不按 len(accs) 预分配**：3000 个账号通常只承载 1–2 份模板事实，
	// 按账号数预分配等于把"按账号重算"换成"按账号预留"。
	seen := make(map[tplRouteFactsKey]struct{})
	models := make(map[string]struct{}) // 全组模型并集：只服务 blanket 展开
	blanket := make(map[domain.RequestFormat]bool, len(formats))

	for _, a := range accs {
		av := a.static.Load()
		tpl := av.tpl
		if tpl == nil {
			continue
		}
		k := av.key
		fk := tplRouteFactsKey{
			credType:         k.credentialType,
			modelsDigest:     k.modelsDigest,
			formatModelsKey:  k.formatModelsKey,
			supportedFormats: k.supportedFormats,
			modelMappingKey:  k.modelMappingKey,
		}
		if _, dup := seen[fk]; dup {
			continue
		}
		seen[fk] = struct{}{}

		// 模板模型空间（推论 A 的"该空间"）：去重后累计，成本 = Σ 去重模板模型数。
		for _, m := range tpl.Models {
			models[m] = struct{}{}
		}
		for _, list := range tpl.FormatModels {
			for _, m := range list {
				models[m] = struct{}{}
			}
		}
		for m := range tpl.ModelMapping {
			models[m] = struct{}{}
		}

		space := tpl.HasModelSpace()
		for _, format := range formats {
			// tplSupportsFormat 就是"BPS 门 ∧ SupportedFormats"，即 FormatSupports 在
			// FormatModels[f] 未配置时的特例 —— blanket 与白名单两个分支共用它，
			// 不许在这里再写一遍 BPS 门（那会是格式白名单的第 10 把锁）。
			if !tplSupportsFormat(tpl, format) {
				continue
			}
			if !space {
				blanket[format] = true
				continue
			}
			if list, ok := tpl.FormatModels[format]; ok {
				// 该格式有逐格式白名单：只有列表成员可服务（空非 nil 列表 = 全禁）。
				for _, m := range list {
					routes[routeKey{format, m}] = &route{}
				}
				continue
			}
			// 未配置逐格式白名单：整个模板模型空间都可在该格式服务。
			for _, m := range tpl.Models {
				routes[routeKey{format, m}] = &route{}
			}
			for _, list := range tpl.FormatModels {
				for _, m := range list {
					routes[routeKey{format, m}] = &route{}
				}
			}
			for m := range tpl.ModelMapping {
				routes[routeKey{format, m}] = &route{}
			}
		}
	}
	// blanket 展开必须在累计完全组模型并集之后（推论 B）：全模型账号贡献的是
	// 全组并集，不是它与某个白名单模板的交集。默认桶 (f,"") 与之同源。
	for f := range blanket {
		routes[routeKey{f, ""}] = &route{}
		for m := range models {
			routes[routeKey{f, m}] = &route{}
		}
	}
	return routes
}

// InvalidateGroup 组级定向重载（接线矩阵：账号变更 → 受影响组）。与全量
// reload 同一"每账号共享实例"纪律：重载组的新实例同时替换 byID 与其账号的
// 其它组引用——Select（经组路由）与 Release（经 byID）必须命中同一计数器，
// 否则多组账号并发计数分裂漂移 → 槽位假满（实证修复）。账号从组移除且
// 不再属于任何组 → 从 byID 移除；仍属其它组 → 保留实例并摘除本组引用。
// 新静态根基于最新 staged-or-published 根合并后 stage 为 pending（原子发布：
// 编译车道发布配对），已发布的完整 pair 在此期间保持可见。
// 静态字段（含 groupIDs）在 snapshotStatic 不可变视图中：写经 publisher.mu +
// 原子指针发布（buildSnapshots/本方法 copy-modify-Store），读经 atomic.Load()
// （发布收集仍持 publisher.mu——纪律，无锁外裸读）。
func (s *Scheduler) InvalidateGroup(groupID int64) {
	s.InvalidateTargets([]int64{groupID}, nil)
}

// InvalidateAccount 供失效链同步重载并暂存账号所属组；SDK 轮转改由去抖器批量提交。
func (s *Scheduler) InvalidateAccount(accountID int64) {
	s.InvalidateTargets(nil, []int64{accountID})
}

// minGID 返回组 ID 集合的最小值——snapshotStatic.gid 的确定性派生。
// 空集合返回 0（不变量：账号至少属于一个组，调用点已保证非空；
// 0 作为哨兵，不会与真实组 ID 混淆——组 ID 为数据库自增正数）。
func minGID(ids []int64) int64 {
	if len(ids) == 0 {
		return 0
	}
	m := ids[0]
	for _, v := range ids[1:] {
		if v < m {
			m = v
		}
	}
	return m
}

// removeGid 摘除 groupIDs 中的指定组（实例共享纪律：组级重载的从组移除路径）。
func removeGid(gids []int64, gid int64) []int64 {
	out := gids[:0]
	for _, g := range gids {
		if g != gid {
			out = append(out, g)
		}
	}
	return out
}

func (s *Scheduler) InvalidateAll() {
	if err := s.reload(context.Background()); err != nil {
		s.log.Warn("scheduler reload failed", logx.Error(err))
	}
}

// Loader 暴露数据源（测试注入用）。
func (s *Scheduler) Loader() Loader { return s.loader }

// InvalidateAllSync 同步全量重载（测试与启动用）。
func (s *Scheduler) InvalidateAllSync() error { return s.reload(context.Background()) }

// InvalidateAllSyncCtx 同步全量重载（响应 ctx 取消；notify
// Dispatcher.FullRefresh 用——断线重连的全量刷新不得耗尽停机预算）。
func (s *Scheduler) InvalidateAllSyncCtx(ctx context.Context) error {
	// The registry runs before workers. Observe durable quota identities
	// before the first authoritative scan; a quiet backstop never repeats it.
	// Worker startup still verifies freshness before opening the listener.
	if h := s.health; h != nil && h.view.Load().origin == nil {
		initial, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := h.Sync(initial)
		cancel()
		if err != nil {
			return err
		}
	}
	return s.reload(ctx)
}

// RangeInFlightAccounts 在同一已发布根分别采样普通账号与绑定的本机正计数，含排空中绑定。
// 未发布静态视图返回 false；成功空载时 byID 是非 nil 空表。
func (s *Scheduler) RangeInFlightAccounts(account, binding func(id, n int64)) bool {
	return s.view.Load().rangeInFlight(func(key admission.ResourceKey, n int64) {
		if key.Kind == admission.BindingResource {
			binding(key.ID, n)
		} else {
			account(key.ID, n)
		}
	})
}

// Runtime 供管理端展示本机运行时视图。快照未加载（启动中/首刷失败）→ 返回
// false（同 Select 模式——裸断言在此 panic，Warn-and-serve 语义下管理端应见
// 未就绪而非进程崩溃）。
func (s *Scheduler) Runtime(accountID int64) (RuntimeInfo, bool) {
	v := s.view.Load()
	if v == nil || v.StaticView() == nil {
		return RuntimeInfo{}, false
	}
	a, ok := v.Account(accountID)
	if !ok {
		return RuntimeInfo{}, false
	}
	st := a.statePtr()
	return RuntimeInfo{
		Status:      st.status,
		Concurrency: a.capacity.concurrency.Load(),
		ErrRate:     float64(a.runtime.errRate.Load()) / errRateScale,
		ErrCount:    st.errCount,
		// 使用时刻来自 sharedRuntime 的独立原子字（与 accState 的 CAS 链无关），
		// 投影成本落在冷面：一次 Load + 一次 time.Unix。
		LastUsedAt: a.runtime.lastUsed(),
	}, true
}

// AccountHealth 账号级冷却聚合（spec 2026-11-14 §3.1）：转发 RuntimeHealth 的
// 只读投影。s.health == nil（未装配健康投影 / 测试最小装配）⇒ false——管理面
// 见到的是「无冷却记录」，而不是崩溃或空档位。
func (s *Scheduler) AccountHealth(accountID int64) (AccountHealth, bool) {
	if s == nil || s.health == nil {
		return AccountHealth{}, false
	}
	return s.health.AccountHealth(accountID)
}

// AccountRuntime 账号运行时视图（/api/admin/overview 聚合专用；含账号名——err_top
// 为账号维度，name = 账号名）。与 RuntimeInfo 同源（快照 EWMA/并发原子读），
// 仅多带聚合所需字段（含 Enabled——手动启停轴）。
type AccountRuntime struct {
	AccountID      int64
	Name           string
	Status         domain.AccountStatus
	Enabled        bool
	MaxConcurrency int
	Concurrency    int64
	ErrRate        float64
	ErrCount       int
}

// Runtimes 本机全部账号运行时快照（与 Runtime 同源）。遍历 byID 快照 map 免锁；
// 冷面调用（管理端聚合 + TTL 缓存摊薄），不涉请求热路径。快照未加载 → nil。
func (s *Scheduler) Runtimes() []AccountRuntime {
	v := s.view.Load()
	if v == nil || v.StaticView() == nil {
		return nil
	}
	byID := v.ByID()
	out := make([]AccountRuntime, 0, len(byID))
	for id, a := range byID {
		av := a.static.Load()
		st := a.statePtr()
		out = append(out, AccountRuntime{
			AccountID:      id,
			Name:           av.acc.Name,
			Status:         st.status,
			Enabled:        av.acc.Enabled,
			MaxConcurrency: av.acc.MaxConcurrency,
			Concurrency:    a.capacity.concurrency.Load(),
			ErrRate:        float64(a.runtime.errRate.Load()) / errRateScale,
			ErrCount:       st.errCount,
		})
	}
	return out
}

// MarkResult 请求结果回流：禁用守卫（同步短路）+ 条件投递→ 规则引擎异步处理。
// 动作应用全部由规则命中后的 typed sink 完成（本方法不触碰状态）。
// kind 直接收 rule.Kind（单一 kind 概念——scheduler 不再有第二套枚举；连接级/
// 5xx 分流由调用点 RuleKindOf 完成）。
func (s *Scheduler) MarkResult(accountID int64, kind rule.Kind, resetAt *time.Time, httpStatus int, errMsg string, model string) {
	v := s.view.Load()
	if v == nil || v.StaticView() == nil {
		return
	}
	a, ok := v.Account(accountID)
	if !ok {
		return
	}
	// 禁用账号的防复活守卫：失效/禁用置位后（failed_at 装载或 FailAccount 内存
	// 置 disabled），在途请求完成时不得投递事件——规则可能把它恢复。禁用账号
	// 不参与选号，err/429 分支同样不可能合法触发于其上，统一在此短路（不投递）。
	if a.statePtr().status == domain.StatusDisabled {
		return
	}
	// 条件投递：规则表无 kind=nil/ok 规则时 ok 事件不投递
	// （无恢复规则时成功结果不影响任何状态，省队列与处理开销）。
	if kind == rule.KindOK && !s.rule.NeedsOKEvents() {
		return
	}
	var hp *int
	if httpStatus > 0 {
		hp = &httpStatus
	}
	av := a.static.Load() // 静态字段视图一次取用（评审 Critical 修复）
	fp, err := candidateFingerprint(&av.acc)
	if err != nil {
		// 指纹是规则 sink / persist 围栏所需的候选人身份，缺失的事件无法应用：
		// 显式跳过并计数（此前错误被吞，投递出无身份事件）。
		s.fingerprintSkips.Add(1)
		return
	}
	ev := rule.Event{
		AccountID:                accountID,
		TemplateID:               av.acc.TemplateID,
		GroupID:                  groupIDPtr(av.eventGID()),
		ExpectedIdentityRevision: av.acc.IdentityRevision,
		ExpectedFailureEpoch:     av.acc.FailureEpoch,
		Kind:                     kind,
		HTTPStatus:               hp,
		Model:                    model,
		ErrorMessage:             errMsg,
		ResetAt:                  resetAt,
		OccurredAt:               s.timeNow(),
		CandidateFingerprint:     fp,
	}
	s.ruleEventsSubmitted.Add(1)
	s.rule.Enqueue(ev)
}

// RuleEventsSubmitted MarkResult 累计提交给规则引擎的事件数（观测与测试用：断言
// “某路径不 MarkResult”时取前后差值——规则表对该 kind 是否配了动作都能看见，
// 不依赖健康投递）。
func (s *Scheduler) RuleEventsSubmitted() uint64 { return s.ruleEventsSubmitted.Load() }

// FailAccount 账号失效摘除（SDK 接入——统一失效回调处理链第二步，
// sdkbridge.HandleFailure 调用；冷面低频）：快照置 StatusDisabled（运行时
// 摘除）。持久化事实 = failed_at（同链第一步 FailAccountCAS/SetAccountFailed
// 已落库；重启快照重载经 runtimeStatusFor 仍摘除——恢复唯一入口 /recover
// fenced 端点清 failed_at + revision +1）。复用既有机制：选号 disabled 过滤
// 与 MarkResult 防复活守卫（置位后快照为 disabled，在途请求结果回流短路不
// 投递规则事件）。与规则引擎动作同构但**不投递规则事件**：失效是 SDK 上报
// 的既成事实，不参与规则判定（规则可能把它恢复）。
func (s *Scheduler) FailAccount(accountID int64) {
	v := s.view.Load()
	if v == nil || v.StaticView() == nil {
		return
	}
	a, ok := v.Account(accountID)
	if !ok {
		return // 快照外账号（已移除/未知）：无状态可改
	}
	// copy-on-write CAS：快照置位对并发转换串行化。disabled 幂等早退：账号
	// 已 disabled（失效上报重复到达）时直接返回——终态 disabled 不变。
	// cur 恒非 nil（构造即初始化）。失效原因审计落库由失效链 DB 步负责
	// （last_error 列），内存态不再保留副本。
	now := s.timeNow()
	for {
		cur := a.runtime.state.Load()
		if cur.status == domain.StatusDisabled {
			return
		}
		st := *cur
		st.status = domain.StatusDisabled
		if !a.runtime.state.CompareAndSwap(cur, &st) {
			continue // 并发转换已发生——重读重试（disabled 对双方都是吸收态，必然终止）
		}
		// 触碰时刻与 disabled 转换同批落定：只有转换真的发生才记（幂等早退与
		// CAS 失败重试都不会刷时间）。这里挪出 CAS 之外是安全的——观测字与
		// accState 是两个独立的原子位点，互不覆盖是结构性质。
		a.runtime.markUsed(now)
		return
	}
}

func (s *Scheduler) failureEvent(accountID int64, kind rule.Kind, errMsg string) rule.Event {
	v := s.view.Load()
	if v == nil {
		return rule.Event{AccountID: accountID, Kind: kind, ErrorMessage: errMsg}
	}
	a, ok := v.Account(accountID)
	if !ok {
		return rule.Event{AccountID: accountID, Kind: kind, ErrorMessage: errMsg}
	}
	av := a.static.Load()
	fp, err := candidateFingerprint(&av.acc)
	if err != nil {
		s.fingerprintSkips.Add(1)
		return rule.Event{AccountID: accountID, Kind: kind, ErrorMessage: errMsg}
	}
	return rule.Event{AccountID: accountID, TemplateID: av.acc.TemplateID, GroupID: groupIDPtr(av.eventGID()), Kind: kind, ErrorMessage: errMsg, CandidateFingerprint: fp, ExpectedIdentityRevision: av.acc.IdentityRevision, ExpectedFailureEpoch: av.acc.FailureEpoch}
}

// RuleKindOf 连接级/5xx 事件分流（单点 helper，分流外移到调用点——9 处
// 跨包引用：failoverLoop 5xx/0 分支、ws_relay 中继失联/心跳错误、caller 各
// statusOf(err)==0 调用点）：code==0 → network（独立 kind，规则窗口与 5xx 各自
// 判定）；≥500 → 5xx；1-499 为不可达防御（调用点恒 0/≥500，4xx 走骨架透传不至此）
// → 5xx。429/4xx/ok 调用点显式传 rule.Kind429/Kind4xx/KindOK。
func RuleKindOf(httpStatus int) rule.Kind {
	if httpStatus == 0 {
		return rule.KindNetwork
	}
	return rule.Kind5xx
}

// Classify 错误事件分类决策（failoverLoop 错误分支调用；对齐 MarkResult 模式
// 的 scheduler 包装）：快照取 TemplateID/GroupID（对齐 MarkResult——调用方
// 事件构造无快照访问）后委托规则引擎首中分类。返回 then（ResponseCode nil=透传上游码，CustomMessage nil=未指定文案）与 punish
// （true = 命中规则有惩罚动作——Throttle 或 FailAccount，应投递
// MarkResult 让 worker 精确应用——含窗口条件规则的"可能命中"保守判定）。
// 头透传与 kind 解耦：ResponseCode==nil 且上游带 Retry-After/X-Retry-After 才透，否则不透不伪造。
// default429 仅标记首中规则与 seed-429 完全等价，不改变 punish。
// 在途账号可能已被移除；缺视图或缺账号沿用规则未命中的安全默认。
func (s *Scheduler) Classify(ev rule.Event) (then domain.RuleThen, punish bool, default429 bool) {
	v := s.view.Load()
	if v == nil || v.StaticView() == nil {
		return rule.Unmatched(ev.Kind)
	}
	a, ok := v.Account(ev.AccountID)
	if !ok {
		return rule.Unmatched(ev.Kind)
	}
	av := a.static.Load() // 静态字段视图一次取用（评审 Critical 修复）
	ev.TemplateID = av.acc.TemplateID
	ev.GroupID = groupIDPtr(av.eventGID())
	return s.rule.ClassifyWithDefault429(ev)
}

func groupIDPtr(gid int64) *int64 {
	if gid <= 0 {
		return nil
	}
	return &gid
}

// FlushRules 同步处理规则引擎队列中的全部事件（仅测试与优雅关闭用）：
// MarkResult 为异步投递，需要立即断言快照的测试先排空队列。
func (s *Scheduler) FlushRules() {
	s.rule.Flush(context.Background())
}

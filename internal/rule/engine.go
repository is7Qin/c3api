// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package rule 实现规则引擎（可编排状态管理）：事件 → 有界 channel → 规则 worker
// （priority 首中匹配）→ typed 动作（Throttle→RuntimeHealth / FailAccount→latch+CAS）
// + 响应整形。scheduler.MarkResult 的硬编码状态机由本包替代：scheduler 只做禁用
// 守卫 + 事件投递（条件投递），持久状态列已随 cutover 删除。
package rule

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

// Kind 事件类别（单一 kind 概念；连接级/5xx 分流由 scheduler.RuleKindOf 在
// 调用点完成——scheduler 不再有第二套枚举）。
//
// canonical 定义在 internal/domain（domain.RuleKind）：用户端 handler 也要用这
// 同一批类别做「错误类型 → 类别」映射，但它不该 import 整个规则引擎（引擎含
// 匹配、惩罚、持久化，属执行面）。这里用**别名**而非新类型——既有调用点
// （proxy / scheduler / 本包）持有的仍是同一个类型，String() 随类型留在 domain，
// 于是全部引用零改动。
//
// ⚠ 数值、顺序、String 一律改 domain 那一份，本文件只是搬运入口；在这里重新
// 赋值就是造第二套枚举（KindTimeout 曾靠 iota 续行，与 KindNetwork 撞成同值
// 4，String 直接报 duplicate case）。
type Kind = domain.RuleKind

const (
	// 6 个常量全部显式赋 domain 值：任何一行留空都会靠"上一行 +1"续值，
	// 与 domain 的真实数值脱钩（见上）。
	KindOK      = domain.RuleKindOK
	Kind429     = domain.RuleKind429
	Kind4xx     = domain.RuleKind4xx
	Kind5xx     = domain.RuleKind5xx
	KindNetwork = domain.RuleKindNetwork
	// KindTimeout 上游预算内零产出（SDK WS 读空闲 / 网关 UpstreamStreamTimeout）。
	// **必须追加在末尾**：数值是 iota，插在中间会改掉已落库/已序列化事件的整数
	// 语义（streamFailureHealth 用 `f.Kind == 0` 判「不投递健康」）。
	KindTimeout = domain.RuleKindTimeout
)

// kindFromString when.kind 字符串 → 事件类别；未知值返回负值（永不匹配，
// 非法 kind 在 ValidateWhen 已被拒绝）。
func kindFromString(s string) Kind {
	switch s {
	case "ok":
		return KindOK
	case "429":
		return Kind429
	case "4xx":
		return Kind4xx
	case "5xx":
		return Kind5xx
	case "network":
		return KindNetwork
	case "timeout":
		return KindTimeout
	}
	return -1
}

// Event 请求结果事件（由 scheduler.MarkResult 构造投递）。
type Event struct {
	AccountID            int64
	TemplateID           int64
	GroupID              *int64
	Model                string
	Kind                 Kind
	HTTPStatus           *int
	ErrorMessage         string
	ResetAt              *time.Time
	OccurredAt           time.Time // 零值由引擎填充为当前时间
	RouteClassID         string    // canonical RouteClassID hex; account_route scope 必须非空
	QualityClassID       string    // Candidate QualityClassID hex; account_route scope 必须非空
	CandidateFingerprint string    // canonical candidate identity hex
	// ExpectedIdentityRevision 携带 K（identity_revision），不是 C。失败事件
	// 在它被计算时所见的身份纪元；下游（scheduler/sink.go:74 把它喂进
	// K 参数化的 HealthKey.IdentityRevision；rule_persist.go 把它喂进 K-guarded 的
	// FailAccountCAS）一律按 K 解释。命名显式带 Identity，防止被误读为
	// lifecycle_revision（客户端 CAS 令牌）。
	ExpectedIdentityRevision int64
	// ExpectedFailureEpoch 携带判决代际 E（account.failure_epoch）：事件被计算时所见
	// 的判决环境代际。下游（rulepersist）把它喂进 E-guarded 的 FailAccountCAS。
	// 与 ExpectedIdentityRevision **同源冻结**（同一份快照里的两个字段）：现读会让
	// "同一事件的 E"随到达时刻漂移，围栏等于没有。0 = 未携带 ⇒ 落库侧 fail-closed。
	ExpectedFailureEpoch int64
}

// HealthSink typed health action sink.
// Throttle: account 作用全 RouteClass wildcard；account_route 作用单 RouteClass.
// FailAccount: source=rule, 以身份纪元 K 作 CAS guard（事件携带的
// ExpectedIdentityRevision）。
type HealthSink interface {
	Throttle(ev Event, th domain.ThrottleAction) error
	FailAccount(ev Event) error
}

// PersistItem is the bounded asynchronous persistence queue item.
type PersistItem struct {
	Event Event
	Then  domain.RuleThen
}

// PersistFunc is the injectable persistence execution surface.
// Must accept context and honor cancellation.
type PersistFunc func(ctx context.Context, item PersistItem) error

// Config 引擎配置。
type Config struct {
	EventQueueSize   int // 事件准入队列容量，默认 4096
	PersistQueueSize int // 持久化同步队列容量，默认 1024
}

// defaultWindowSeconds 未配 window_seconds 的规则默认统计窗口。
const defaultWindowSeconds = 60

// defaultRuleDropWarnThreshold 事件丢弃累计告警阈值（热点修复 B，对齐 errlog
// 模式）：丢弃计数 ≥ 阈值后 Warn 恰好一次（有界队列风暴丢弃的可观测面；队列
// 排空后边沿回落——每风暴一次，不刷屏）。默认 10_000（对齐 errlog 默认且风暴
// 实测 12,355 恰可触发一次）。实例字段 dropWarnThreshold 由此默认值初始化；
// 测试经实例注入小阈值（不再是包级可变全局）。
const defaultRuleDropWarnThreshold int64 = 10_000

// compiledRule 预编译规则：domain.Rule 纯数据 + 三 Set 只读视图。
// 编译后只读无锁，Classify 热路径零分配。
type compiledRule struct {
	domain.Rule
	httpStatusSet *intSet
	modelSet      *stringSet
	containsSet   *substringSet
	default429    bool
}

func compileRule(r domain.Rule) (compiledRule, error) {
	httpSet, err := newIntSet(r.When.HTTPStatusIn)
	if err != nil {
		return compiledRule{}, err
	}
	mSet, err := newStringSet(r.When.ModelIn)
	if err != nil {
		return compiledRule{}, err
	}
	cSet, err := newSubstringSet(r.When.ErrorMessageContainsIn)
	if err != nil {
		return compiledRule{}, err
	}
	return compiledRule{Rule: r, httpStatusSet: httpSet, modelSet: mSet, containsSet: cSet}, nil
}

func compileRules(in []domain.Rule) ([]compiledRule, error) {
	out := make([]compiledRule, 0, len(in))
	seed := seed429()
	for _, r := range in {
		cr, err := compileRule(r)
		if err != nil {
			return nil, err
		}
		// Compare the live rule by value on reload, independent of database ID and timestamps.
		cr.default429 = r.Name == seed.Name && r.Enabled == seed.Enabled && r.Priority == seed.Priority &&
			r.DeletedAt == nil && reflect.DeepEqual(r.When, seed.When) && reflect.DeepEqual(r.Then, seed.Then)
		out = append(out, cr)
	}
	return out, nil
}

// ruleStore 消费者定义的窄接口：只含本包真正调用的 3 个方法。
//
// 为什么不继续用 repository.RuleStore（6 方法）：本包只调 ListRules /
// CountRules / CreateRule，宽接口把 UpdateRule/DeleteRule/DeleteRulesBatch 也拉进
// 契约，还逼 rule 为几次 errors.Is 而 import 整个存储实现层。Go 的结构化类型
// 让 repository.RuleStore 自动满足它，无需任何显式实现声明。
type ruleStore interface {
	ListRules(ctx context.Context, enabled *bool) ([]domain.Rule, error)
	CreateRule(ctx context.Context, r domain.Rule) (int64, error)
	CountRules(ctx context.Context) (int64, error)
}

// RuleEngine 规则引擎：加载 enabled 规则（priority 升序）、逐规则首中匹配、
// 窗口计数维护与 worker 消费循环（Name/Start/Close 见 worker.go）。
type RuleEngine struct {
	cfg   Config
	store ruleStore
	log   *logx.Logger

	ch      chan Event
	dropped atomic.Uint64
	// dropWarnThreshold 丢弃告警阈值（构造期默认 defaultRuleDropWarnThreshold；
	// 测试经实例字段注入小阈值，替代旧的包级可变全局 ruleDropWarnThreshold）。
	dropWarnThreshold int64
	// warnDropped 丢弃告警边沿（热点修复 B）：≥ 阈值告警恰好一次；队列排空
	// 后回落（resetDropWarnIfDrained）——每风暴一次，不刷屏。
	warnDropped atomic.Bool

	healthSink      HealthSink
	persistCh       chan PersistItem
	persistFn       PersistFunc
	matched         atomic.Uint64
	persistDropped  atomic.Uint64
	persistFailures atomic.Uint64
	// 失败四分类（spec 2026-11-14 §2）：只记分类，总数 persistFailures 语义不变
	// （未分类的 PersistErrOther 只进总数）。分类由 scheduler 侧 wrap 的
	// rule.PersistError 提供——rule 不 import scheduler（依赖方向 scheduler → rule）。
	persistMissingRevision     atomic.Uint64
	persistMissingFingerprint  atomic.Uint64
	persistFingerprintMismatch atomic.Uint64
	persistStaleRevision       atomic.Uint64
	persistPending             atomic.Int64 // queued + inflight

	rules   []compiledRule // enabled、priority 升序（预编译）
	rulesMu sync.RWMutex

	needsOK atomic.Bool

	wm windowMap

	timeNow   func() time.Time
	startOnce atomic.Bool

	persistCtx    context.Context
	persistCancel context.CancelFunc
	persistDone   <-chan struct{}
	persistMu     sync.Mutex
}

// New 只建结构（不加载规则——由 Reload 显式完成）。sink/persist 经构造
// 一次性注入（nil = 沿用跳过语义）：装配后不可变，无 Set* 回填——构造环
// 已结构性消除（latch/hub 先行，见 cmd/server/main.go 装配序）。
func New(cfg Config, store ruleStore, log *logx.Logger, sink HealthSink, persist PersistFunc) *RuleEngine {
	q := cfg.EventQueueSize
	if q <= 0 {
		q = 4096
	}
	pq := cfg.PersistQueueSize
	if pq <= 0 {
		pq = 1024
	}
	return &RuleEngine{
		cfg:               cfg,
		store:             store,
		log:               log,
		healthSink:        sink,
		persistFn:         persist,
		ch:                make(chan Event, q),
		persistCh:         make(chan PersistItem, pq),
		dropWarnThreshold: defaultRuleDropWarnThreshold,
		timeNow:           time.Now,
	}
}

// AdmissionDropped 有界准入队列丢弃累计（Enqueue full）。
func (e *RuleEngine) AdmissionDropped() int64 { return int64(e.dropped.Load()) }

// MatchedActions 命中 typed Throttle/FailAccount 动作计数。
func (e *RuleEngine) MatchedActions() int64 { return int64(e.matched.Load()) }

// PersistDropped 持久化同步队列满丢弃累计。
func (e *RuleEngine) PersistDropped() int64 { return int64(e.persistDropped.Load()) }

// PersistFailures 持久化执行失败累计。
func (e *RuleEngine) PersistFailures() int64 { return int64(e.persistFailures.Load()) }

// countPersistFailure 记一次持久化失败：总是推进总数（原语义：含未分类），
// 再按 rule.PersistError.Kind 额外推进四个分类字段之一（spec 2026-11-14 §2）。
// 未包装的错误（含 health sink 失败、仓储 IO 故障）只进总数——分类字段
// 不会因为「不知道原因」而虚增。
func (e *RuleEngine) countPersistFailure(err error) {
	e.persistFailures.Add(1)
	switch ClassifyPersistError(err) {
	case PersistErrMissingRevision:
		e.persistMissingRevision.Add(1)
	case PersistErrMissingFingerprint:
		e.persistMissingFingerprint.Add(1)
	case PersistErrFingerprintMismatch:
		e.persistFingerprintMismatch.Add(1)
	case PersistErrStaleRevision:
		e.persistStaleRevision.Add(1)
	}
}

// PersistQueued 当前持久化 pending（queued + in-flight）— fixes len(channel) lie.
func (e *RuleEngine) PersistQueued() int { return int(e.persistPending.Load()) }

// PersistQueuedChannelLen exposes raw channel length for tests (should not be used for metrics).
func (e *RuleEngine) PersistQueuedChannelLen() int { return len(e.persistCh) }

// PersistCap 持久化队列容量。
func (e *RuleEngine) PersistCap() int { return cap(e.persistCh) }

// NeedsOKEvents 规则表中是否存在需要 ok 事件投递的规则（when.kind 为 nil 或 "ok"）——
// scheduler 据此条件投递（种子恢复规则 kind=ok 必须投递，否则成功恢复永不触发）。
func (e *RuleEngine) NeedsOKEvents() bool { return e.needsOK.Load() }

// Reload 全量加载 enabled 规则（priority 升序）；空表先写种子（seedRules）。
// 失败返回 error——规则表是状态管理唯一路径，main 收到错误即 fatalf。
func (e *RuleEngine) Reload(ctx context.Context) error {
	rules, err := e.store.ListRules(ctx, new(true))
	if err != nil {
		return fmt.Errorf("rule engine reload: %w", err)
	}
	if len(rules) == 0 {
		if err := e.seedRules(ctx); err != nil {
			return err
		}
		rules, err = e.store.ListRules(ctx, new(true))
		if err != nil {
			return fmt.Errorf("rule engine reload after seed: %w", err)
		}
	}
	// store 契约已保证 priority 升序；防御性再排一次。
	slices.SortFunc(rules, func(a, b domain.Rule) int { return a.Priority - b.Priority })

	needsOK := false
	maxWindow := 0
	for _, r := range rules {
		if r.When.Kind == nil || *r.When.Kind == "ok" {
			needsOK = true
		}
		if r.When.WindowSeconds != nil && *r.When.WindowSeconds > maxWindow {
			maxWindow = *r.When.WindowSeconds
		}
	}
	compiled, err := compileRules(rules)
	if err != nil {
		return err
	}
	e.rulesMu.Lock()
	e.rules = compiled
	e.rulesMu.Unlock()
	e.needsOK.Store(needsOK)
	// 窗口重建：覆盖规则集最大窗口；计数清零（重载语义，规则变更后旧计数不可信）。
	e.wm.reset(time.Duration(maxWindow)*time.Second, needsOK)
	return nil
}

func seed429() domain.Rule {
	return domain.Rule{
		Name: "seed-429", Enabled: true, Priority: 10,
		When: domain.RuleWhen{Kind: new("429")},
		Then: domain.RuleThen{
			Throttle:      &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeRetryAfter, UseReset: true},
			CustomMessage: new("rate limited"),
		},
	}
}

// seedRules 规则表为空时写入种子规则（fresh setup 哲学；kind=error
// 旧规则不迁移——管理面重建；ResponseCode/CustomMessage nil=不覆写，拒绝内容仅按来源和协议公开；
// 惩罚动作全部 typed throttle——持久 status/cooldown 已随 cutover 删除，
// 临时健康由 RuntimeHealth（Redis OPEN/RETRY_AFTER + 探针恢复）唯一承载）：
//
//	seed-429（p10）      kind=429   → throttle(account, retry_after, use_reset) + ResponseCode nil(透429) + CustomMessage "rate limited"（码透文不透；ResetAt 缺失回落 30s 默认）
//	seed-4xx-400（p15）  kind=4xx + http_status=400 → Then{}（与用户规则的空动作等价，不覆写、不惩罚；其余 4xx 无匹配默认归一 502）
//	seed-5xx-503-overload（p16）kind=5xx + error_message_contains="overload"（小写敏感）→ ResponseCode nil +
//	                    CustomMessage nil（5xx 侧 overload 不覆写、不惩罚；非过载文案落回 seed-5xx 归一）
//	                    不要求 http_status=503 的原因：已提交的流内失败按规范 §3.1 不合成状态码
//	                    （status_code=0 ⇒ 规则事件 HTTPStatus 恒 nil），旧版「kind+503+overload」
//	                    对已提交流永远不命中，于是上游过载被 seed-5xx 罚 10 分钟；改后只按
//	                    类别+文案匹配并**按 kind 分述**：已提交 5xx+overload 由本条免罚；
//	                    未提交的零状态 network+overload（zeroStatusFailureClass 归 network）
//	                    由下面 p17 归一不罚——两条路径都命中，但文案形态各自沿用既有行为。
//	seed-network-overload（p17）kind=network + error_message_contains="overload"（小写敏感）→
//	                    ResponseCode 502 + CustomMessage "Upstream request failed"（无 throttle/fail_account
//	                    ⇒ punish=false、不投递 MarkResult、不冷却；客户端面与 seed-network 逐字段相同）。
//	                    匹配面是规则层的 kind+文案，覆盖所有落 network 且文案含 overload 的失败
//	                    （未提交 in-band 载荷 / pre-delivery / codex WS 等）；非 overload 仍落 seed-network 5s。
//	seed-timeout（p18）   kind=timeout → throttle(account, open, 10m) + 502/"Upstream request failed"
//	                     （上游预算内零产出；**不带 http_status 条件**——已提交的流内失败
//	                     按 §3.1 不合成状态码（status_code=0），带 status 条件永不命中）
//	seed-5xx（p20）      kind=5xx   → throttle(account, open, 10m) + 502/"Upstream request failed"（归一）
//	seed-network（p25）  kind=network → throttle(account, open, 5s) + 502/"Upstream request failed"
//	                       （连接级独立类型——原连接级 5s 语义，不吃 10m；overload 文案先被 p17 命中）
//
// 恢复无种子规则：RuntimeHealth 探针（OPEN/RETRY_AFTER 到期 → PROBING → 探测
// 成功 READY）是唯一恢复路径，成功事件不再驱动状态机。
//
// 多实例种子幂等（设计文档 §1.5 / R2）：两实例同时空表启动 → 双双进入本方法，
// name/priority 唯一约束（ent schema 已有）保证只有一个实例的插入成功；失败方
// 收到 ErrConflict——忽略继续（各实例插入同一份种子，并集收敛为完整七份，
// Reload 随后重列规则集）。不做 SELECT 后再插的"先查后写"（查与写之间仍有
// 竞态窗口，唯一约束兜底才是治本）。
func (e *RuleEngine) seedRules(ctx context.Context) error {
	n, err := e.store.CountRules(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	throttleOpen := func(ms int64) *domain.ThrottleAction {
		d := ms
		return &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: &d}
	}
	seeds := []domain.Rule{
		seed429(),
		{
			Name: "seed-4xx-400", Enabled: true, Priority: 15,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(400)},
			Then: domain.RuleThen{},
		},
		{
			Name: "seed-5xx-503-overload", Enabled: true, Priority: 16,
			When: domain.RuleWhen{Kind: new("5xx"), ErrorMessageContains: new("overload")},
			Then: domain.RuleThen{},
		},
		{
			// network+overload（零状态未提交的 in-band 过载载荷）：与 5xx 侧 p16 同策略
			// （过载不是账号坏）但保留归一文案——ResponseCode/CustomMessage 与 seed-network
			// 逐字段相同，故客户端面不变；无 Throttle/FailAccount ⇒ punish=false、不冷却。
			Name: "seed-network-overload", Enabled: true, Priority: 17,
			When: domain.RuleWhen{Kind: new("network"), ErrorMessageContains: new("overload")},
			Then: domain.RuleThen{ResponseCode: new(502), CustomMessage: new("Upstream request failed")},
		},
		{
			// 上游预算内零产出：冷却 10m（与 5xx 同档）。不带 http_status 条件——
			// 已提交的流内失败恒无状态码（§3.1），带条件则永不命中（同
			// seed-5xx-503-overload 的历史教训）。
			Name: "seed-timeout", Enabled: true, Priority: 18,
			When: domain.RuleWhen{Kind: new("timeout")},
			Then: domain.RuleThen{Throttle: throttleOpen(10 * 60 * 1000), ResponseCode: new(502), CustomMessage: new("Upstream request failed")},
		},
		{
			Name: "seed-5xx", Enabled: true, Priority: 20,
			When: domain.RuleWhen{Kind: new("5xx")},
			Then: domain.RuleThen{Throttle: throttleOpen(10 * 60 * 1000), ResponseCode: new(502), CustomMessage: new("Upstream request failed")},
		},
		{
			Name: "seed-network", Enabled: true, Priority: 25,
			When: domain.RuleWhen{Kind: new("network")},
			Then: domain.RuleThen{Throttle: throttleOpen(5000), ResponseCode: new(502), CustomMessage: new("Upstream request failed")},
		},
	}
	for _, s := range seeds {
		if _, err := e.store.CreateRule(ctx, s); err != nil {
			if errors.Is(err, storeerr.ErrConflict) {
				continue // 并发实例已插同名/同 priority 种子（R2）：跳过，并集收敛
			}
			return fmt.Errorf("create seed rule %s: %w", s.Name, err)
		}
	}
	return nil
}

// ReloadRules 规则表全量重载（invalidate.RulesReloader 适配 装配
// invalidate.Config.Rules）：与 Reload 同一实现——重载清窗口计数，全实例同步
// 执行语义（设计文档 §1.5，NOTIFY Rules:true 远端变更触发）。
func (e *RuleEngine) ReloadRules(ctx context.Context) error { return e.Reload(ctx) }

// matchBasic 单值+预编译 Set 早退（零分配）。唯一实现：热路径
// HandleEvent/ClassifyWithDefault429 直接调用；非热路径 Match 先把 when 编译成 compiledRule
// 再走同一函数，杜绝两套判定漂移。
func matchBasic(ev Event, r compiledRule) bool {
	if r.When.Kind != nil && kindFromString(*r.When.Kind) != ev.Kind {
		return false
	}
	if r.When.AccountID != nil && ev.AccountID != *r.When.AccountID {
		return false
	}
	if r.When.TemplateID != nil && ev.TemplateID != *r.When.TemplateID {
		return false
	}
	if r.When.GroupID != nil && (ev.GroupID == nil || *ev.GroupID != *r.When.GroupID) {
		return false
	}
	if r.When.HTTPStatus != nil && (ev.HTTPStatus == nil || *r.When.HTTPStatus != *ev.HTTPStatus) {
		return false
	}
	if r.httpStatusSet != nil && !r.httpStatusSet.contains(ev.HTTPStatus) {
		return false
	}
	if r.When.Model != nil && *r.When.Model != ev.Model {
		return false
	}
	if r.modelSet != nil && !r.modelSet.contains(ev.Model) {
		return false
	}
	if r.When.ErrorMessageContains != nil && !strings.Contains(ev.ErrorMessage, *r.When.ErrorMessageContains) {
		return false
	}
	if r.containsSet != nil && !r.containsSet.contains(ev.ErrorMessage) {
		return false
	}
	if th := r.Then.Throttle; th != nil && th.Scope == domain.ThrottleScopeAccountRoute {
		return ev.RouteClassID != "" && ev.QualityClassID != ""
	}
	return true
}

// QuotaFloor 只读首条适用的无窗口规则，提取账号级显式时长。
// 不预判窗口、不计数、不执行动作；即使首中没有下界也不再看后续规则。
func (e *RuleEngine) QuotaFloor(ev Event) time.Duration {
	e.rulesMu.RLock()
	rules := e.rules
	e.rulesMu.RUnlock()
	for _, r := range rules {
		if ruleNeedsWindow(r.When) || !matchBasic(ev, r) {
			continue
		}
		th := r.Then.Throttle
		if th == nil || th.Scope != domain.ThrottleScopeAccount ||
			(th.Mode != domain.ThrottleModeOpen && th.Mode != domain.ThrottleModeRetryAfter) ||
			th.DurationMs == nil || *th.DurationMs <= 0 || *th.DurationMs > math.MaxInt64/int64(time.Millisecond) {
			return 0
		}
		return time.Duration(*th.DurationMs) * time.Millisecond
	}
	return 0
}

// matchWindow 窗口条件判定（非热路径，次数/比例）。
func matchWindow(w domain.RuleWhen, wc windowSnapshot) bool {
	if w.Count429GE != nil && wc.t429 < *w.Count429GE {
		return false
	}
	if w.CountFailureGE != nil && wc.failure < *w.CountFailureGE {
		return false
	}
	if w.CountOKGE != nil && wc.ok < *w.CountOKGE {
		return false
	}
	if w.CountTotalGE != nil && wc.total() < *w.CountTotalGE {
		return false
	}
	if w.Ratio429GE != nil && !ratioPass(wc.t429, wc.total(), w.CountTotalGE, *w.Ratio429GE) {
		return false
	}
	if w.RatioFailureGE != nil && !ratioPass(wc.failure, wc.total(), w.CountTotalGE, *w.RatioFailureGE) {
		return false
	}
	return true
}

// HandleEvent 同步处理单个事件：窗口计数 → 逐规则 Match（首中）→ typed 动作
// （Throttle/FailAccount→HealthSink）+ 持久化入队。
// worker 消费循环与测试共用。命中不清零窗口计数——滑动自然衰减，
// 升级阶梯（如 60s 内 ≥5 error → 更重惩罚）不被低阈值规则清零阻断。
// 未命中仅更新计数。
// whole action path remains best-effort. After match, local sink immediately,
// then nonblocking enqueue to bounded persist queue; persist queue full or write failure
// never blocks request/rule worker.
// matched_actions counts only typed Throttle/FailAccount accepted (shaping-only matches do not count).
func (e *RuleEngine) HandleEvent(ctx context.Context, ev Event) {
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = e.timeNow()
	}
	e.wm.Add(ev)

	e.rulesMu.RLock()
	rules := e.rules
	e.rulesMu.RUnlock()

	for _, r := range rules {
		wc := windowSnapshot{}
		if ruleNeedsWindow(r.When) {
			wc = e.wm.Snapshot(ev.AccountID, ruleWindowSeconds(r.When), ev.OccurredAt)
		}
		if !matchBasic(ev, r) {
			continue
		}
		if !matchWindow(r.When, wc) {
			continue
		}
		if r.Then.Throttle != nil {
			sink := e.healthSink
			if sink != nil {
				if err := sink.Throttle(ev, *r.Then.Throttle); err != nil {
					e.countPersistFailure(err)
					e.log.Warn("health throttle failed", logx.Error(err))
				}
			}
			e.matched.Add(1)
			e.enqueuePersist(ev, r.Then)
			return
		}
		if r.Then.FailAccount {
			sink := e.healthSink
			if sink != nil {
				if err := sink.FailAccount(ev); err != nil {
					e.countPersistFailure(err)
					e.log.Warn("health fail-account failed", logx.Error(err))
				}
			}
			e.matched.Add(1)
			e.enqueuePersist(ev, r.Then)
			return
		}
		// Shaping-only / no-action match: first-hit wins, no state side effect
		// (response shaping is executed by Classify on the proxy side).
		return
	}
}

func (e *RuleEngine) enqueuePersist(ev Event, then domain.RuleThen) {
	if e.persistCh == nil {
		return
	}
	e.persistPending.Add(1)
	select {
	case e.persistCh <- PersistItem{Event: ev, Then: then}:
		// reserved pending stays
	default:
		e.persistPending.Add(-1)
		if e.persistPending.Load() < 0 {
			e.persistPending.Store(0)
		}
		e.persistDropped.Add(1)
	}
}

// persistDoneChan returns current persistDone or nil if not started.
func (e *RuleEngine) persistDoneChan() <-chan struct{} {
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	return e.persistDone
}

//go:fix inline
func boolPtr(b bool) *bool { return new(b) }

//go:fix inline
func intPtr(v int) *int { return new(v) }

//go:fix inline
func strPtr(s string) *string { return new(s) }

// Classify 事件分类决策（错误分支响应/投递决策——scheduler 包装调用，用户面
// err_logs 行级脱敏亦复用）：遍历 enabled 规则（priority 升序首中），首个
// "非窗口条件维度"（kind/http_status/message_contains/account/template/group/
// model）命中者决定结果。窗口条件规则（count_*/ratio_*，ruleNeedsWindow）依赖
// 历史计数，预判不可得——按"可能命中"保守处理（不参与判定，窗口阈值由 worker
// Match 精确裁决；prejudge 命中 → punish 保证事件投递，worker 再精确应用）。
// 指针即意图：then.ResponseCode nil=透传上游码，non-nil=覆写；then.CustomMessage nil=未指定文案，non-nil=覆写；头透传与 kind 解耦（ResponseCode==nil 才透）。
// 返回 then 值拷贝（调用方只读不得修改）与 punish（true = 命中规则有惩罚动作
// ——Throttle 或 FailAccount 任一非 nil/false，应投递 MarkResult 让 worker 精确
// 应用——含窗口条件规则的"可能命中"保守判定）。
// 零分配：仅读规则集切片（RLock 快照）+ 字符串比较。
func (e *RuleEngine) Classify(ev Event) (then domain.RuleThen, punish bool) {
	then, punish, _ = e.ClassifyWithDefault429(ev)
	return then, punish
}

// ClassifyWithDefault429 also reports whether the first match is the exact seed-429 rule.
func (e *RuleEngine) ClassifyWithDefault429(ev Event) (then domain.RuleThen, punish bool, default429 bool) {
	e.rulesMu.RLock()
	rules := e.rules
	e.rulesMu.RUnlock()
	for _, r := range rules {
		if !matchBasic(ev, r) {
			continue
		}
		hasPunish := r.Then.Throttle != nil || r.Then.FailAccount
		return r.Then, hasPunish, r.default429
	}
	return Unmatched(ev.Kind)
}

// Unmatched 无匹配规则或无法取得账号快照时，不透传错误、不惩罚；成功不处理。
func Unmatched(kind Kind) (then domain.RuleThen, punish bool, default429 bool) {
	if kind == KindOK {
		return domain.RuleThen{}, false, false
	}
	return domain.RuleThen{ResponseCode: new(502), CustomMessage: new("upstream rejected request")}, false, false
}

// UnifiedMessage 只取规则提供的公开文案。false 时由调用方按协议和来源决定
// 能否透传真实拒绝，不能回显诊断。第二参数仅为保持调用点对称，此处不使用。
func UnifiedMessage(then domain.RuleThen, _ string) (string, bool) {
	if then.CustomMessage != nil {
		return *then.CustomMessage, true
	}
	return "", false
}

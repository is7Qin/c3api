// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"maps"
	"sync"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
)

// cloneSnapMap 浅拷贝快照 map（语义与原各手写循环逐字一致：恒返回非 nil
// map，nil 输入得空 map；调用方依赖非 nil——见 routing_compiler_extra_test.go:90
// 的 NotNil 断言，故不用 maps.Clone 其 nil→nil 语义）。
func cloneSnapMap[K comparable, V any](in map[K]V) map[K]V {
	out := make(map[K]V, len(in))
	maps.Copy(out, in)
	return out
}

// staticVersion 单独分配，租约冻结两个时钟时不必持有整个静态根。发布后只读。
type staticVersion struct {
	generation, resourceGen uint64
}

// StaticView holds immutable DB-derived state: groups and byID leaves.
// Published leaves never mutate; changed account gets new immutable leaf
// sharing separate runtime/concurrency state, old root stable.
type StaticView struct {
	version *staticVersion
	groups  map[int64]*groupSnapshot
	byID    map[int64]*accountSnapshot
	// Only binding resources need a secondary index. Draining never retains a leaf.
	bindings map[int64]*accountSnapshot
	draining map[int64]*accountCapacity
	facts    map[int64]compilerAccountFacts
	// identityPools 账号级 codex 槽位池注册表，与静态叶**同发布点**：门禁读
	// 的 MaxConcurrency（byID 叶）与 request 认领的池 K 由同一 StaticView
	// 给出，杜绝「门禁上限已变、池仍旧」的双发布路径（P0-3）。nil = 无 codex
	// 账号 / 未装配。发布后不可变（map 不增删）。
	identityPools *identitypool.Registry
	// routeIndex maps events to affected routes. Born at stage with
	// the root, dies with it, read-only between (compile-lane-owned).
	routeIndex *compileRouteIndex
	// Verified ungrouped identities lack compiler facts. Group refreshes share
	// this immutable full-scan proof; present routing facts win.
	ungroupedQuota map[int64]quotaAccountProof
	// Pre-scan watermark of the last full load. Group stages only inherit it.
	coverage accountSetCoverage
}

type accountSetCoverage struct {
	revision int64
	valid    bool
}

func (s *StaticView) covers(setRev int64) bool {
	return s != nil && s.coverage.valid && s.coverage.revision == setRev
}

func (s *StaticView) Generation() uint64 {
	if s.version == nil {
		return 0
	}
	return s.version.generation
}

// 仅在首次发布此根时赋值；未接资源表的根没有签发批次。
func (s *StaticView) setGeneration(gen uint64) {
	if s.version == nil {
		s.version = &staticVersion{}
	}
	s.version.generation = gen
}

func (s *StaticView) Groups() map[int64]*groupSnapshot {
	if s == nil {
		return nil
	}
	return cloneSnapMap(s.groups)
}
func (s *StaticView) ByID() map[int64]*accountSnapshot {
	if s == nil {
		return nil
	}
	return cloneSnapMap(s.byID)
}

func (s *StaticView) Account(id int64) (*accountSnapshot, bool) {
	if s == nil {
		return nil, false
	}
	a, ok := s.byID[id]
	return a, ok
}

// DecisionView holds immutable decision state derived from compiler/runtime.
type DecisionView struct {
	generation uint64
	routes     map[RouteRef]*RouteDecision
	// whole records route coverage for the backstop, not publication atomicity.
	// A full compile establishes coverage. A support-only refresh that would
	// otherwise skip may inherit it from a complete view of the same static
	// root if the route set stays intact. Ordinary scoped merges and holes
	// remain partial. The compile lane sets this before immutable publication.
	whole bool
}

// RouteRef 的 canonical 定义在 internal/api（api/route_ref.go，P3c II）：本包只留
// 别名。构造/归一函数（RouteRefFor / RouteRefForOp / normRouteRef /
// canonicalRouteRefWithOp）留在这里——它们依赖 operationTagForFormat / routeKey 这类
// **路由编译器事实**，搬进契约层就等于让 api 反向知道路由怎么编译。
//
// 别名 ⇒ RouteRefFor(...) 的返回类型与 api.RouteRef 是**同一个类型**，不是第二份
// 身份：`scheduler.RouteRefFor(...)` 与 `api.RouteRef{...}` 混写在类型层面无歧义，
// 也不多一次转换。唯一性由 internal/api/type_uniqueness_gate_test.go 钉住
// （本包不得再出现这四个名字的 StructType 或方法声明）。
type RouteRef = api.RouteRef

// RouteDecision is the immutable published route: compiled candidates own all
// request-independent metadata; the request path only carries a cursor.
type RouteDecision struct {
	Format              string
	RequestedModel      string
	RouteClassID        string
	CallerCategory      string
	OperationTag        string
	Primary             []CompiledCandidate
	Degraded            []CompiledCandidate
	Explore             ExploreDecision
	CacheDomainRing     CacheDomainRing
	CacheDomainAccounts []CacheDomainAccount
	// ContinuationNativeOnly 本路由的候选**全部**支持服务端（原生）
	// previous_response_id 续接（逐 Type 能力位，不是通道）。为真 ⇒ 绑定式续接解析
	// 既不可能命中、也不需要执行；为假（零值）⇒ 必须 fail-closed 地解析绑定。
	//
	// 为什么存**肯定式**而不是 ContinuationIncompatible：零值必须是保守方向。手工
	// 拼装的路由决策（测试替身、未来新增的旁路）不带这一位时，若字段语义是
	// "不兼容"（false=兼容），零值就会静默变成"纯 codex 计划" ⇒ 跳过解析 ⇒ API key
	// 的缺失绑定不再 410、模型静默丢上下文。肯定式的零值反过来是"有人可能不支持
	// 续接" ⇒ 照旧解析，fail-closed。
	//
	// **编译期一次定型**：候选集合在编译完成后不再变（Primary / Explore.Ordered /
	// Degraded 三张不可变表），因此"是否全都原生支持续接"是路由的静态事实，不该在每次
	// 请求上重算（旧实现 PlanHasNonCodexCandidate 在续接请求里回查视图 + 逐候选 map
	// 查找）。AttemptPlan 的构造期只把这一位拷进只读位。
	//
	// 判据来源见 planAllCandidatesNativeContinuation：能力位来自 internal/credential
	// 的逐 Type caps（SupportsContinuation），与执行通道是两条轴。
	ContinuationNativeOnly bool
	// prefixEligible is derived from the format and fingerprinted candidates
	// in all three lanes. Only a compiler-validated route may promote a pick.
	prefixEligible bool
	// Defensive clones drop both the validation flag and the derived index:
	// callers can change the canonical slices and invalidate both.
	validated bool
	affinity  *affinityProjection
	// Incident is the expose-only mark (detect + surface: never reorders
	// lanes, never throttles, never probes). Zero = no incident.
	Incident RouteIncident
}

// ExploreDecision holds deterministic explore ordering over compiled candidates.
type ExploreDecision struct {
	Ordered    []CompiledCandidate
	Weights    map[int64]int
	Cumulative []uint64
	Total      uint64
	// Fallback indexes Ordered. The compiler rejects explore tables larger than
	// uint16, so every index is in range for the immutable canonical table.
	Fallback []uint16
	// ExploreBP is the compiled steady-state exploration share in basis
	// points (0..10000) from ExploreBP(eligible, unknown, primaryCount):
	// 10000 when no Primary serves, 100 when nothing is unknown, capped at
	// 500 otherwise. The select path serves the explore sample first with
	// probability ExploreBP/10000 (canonical lane hash), primary-first
	// otherwise. Zero (hand-built/test decisions) means primary-first.
	ExploreBP int
}

func (d *DecisionView) Generation() uint64 { return d.generation }

func (d *DecisionView) Routes() map[RouteRef]*RouteDecision {
	if d == nil {
		return nil
	}
	out := make(map[RouteRef]*RouteDecision, len(d.routes))
	for k, v := range d.routes {
		out[k] = cloneRouteDecision(v)
	}
	return out
}

func (d *DecisionView) Route(groupID int64, format string, model string) (*RouteDecision, bool) {
	if d == nil || d.routes == nil {
		return nil, false
	}
	// Single canonical accessor: published keys always carry the
	// format-derived OperationTag (compiler/publish normalize), so a raw
	// empty-op probe could only hit keys that can never be published.
	v, ok := d.routes[RouteRefFor(groupID, format, model)]
	if !ok {
		return nil, false
	}
	return cloneRouteDecision(v), true
}

func cloneRouteDecision(in *RouteDecision) *RouteDecision {
	if in == nil {
		return nil
	}
	out := &RouteDecision{
		Format:         in.Format,
		RequestedModel: in.RequestedModel, RouteClassID: in.RouteClassID,
		CallerCategory: in.CallerCategory, OperationTag: in.OperationTag,
		Primary: cloneCompiled(in.Primary), Degraded: cloneCompiled(in.Degraded),
		Explore:                cloneExploreDecision(in.Explore),
		CacheDomainRing:        cloneCacheDomainRing(in.CacheDomainRing),
		CacheDomainAccounts:    append([]CacheDomainAccount(nil), in.CacheDomainAccounts...),
		Incident:               in.Incident,
		ContinuationNativeOnly: in.ContinuationNativeOnly,
		prefixEligible:         in.prefixEligible,
		validated:              false,
	}
	return out
}

func cloneCacheDomainRing(in CacheDomainRing) CacheDomainRing {
	out := CacheDomainRing{}
	if in.Nodes != nil {
		out.Nodes = append([]CacheDomainNode(nil), in.Nodes...)
	}
	if in.Domains != nil {
		out.Domains = append([]string(nil), in.Domains...)
	}
	return out
}

func cloneExploreDecision(in ExploreDecision) ExploreDecision {
	out := ExploreDecision{Total: in.Total, Ordered: cloneCompiled(in.Ordered), ExploreBP: in.ExploreBP}
	if in.Fallback != nil {
		out.Fallback = append([]uint16(nil), in.Fallback...)
	}
	if in.Weights != nil {
		out.Weights = maps.Clone(in.Weights)
	}
	if in.Cumulative != nil {
		out.Cumulative = append([]uint64(nil), in.Cumulative...)
	}
	return out
}

// key-normalized route lookup — the key carries NO RouteClassID hex.
// The hex lived here as a per-request recompute (sha256 + hex encode on every
// select); the steady-state path only borrows the interned per-route hex from
// the found RouteDecision. Publish sites birth the intern once per route via
// routeClassHex; map keys on both sides stay normalized.
func RouteRefFor(groupID int64, format string, model string) RouteRef {
	return RouteRef{GroupID: groupID, Format: format, Model: model, OperationTag: string(operationTagForFormat(format))}
}

func RouteRefForOp(groupID int64, format string, model string, op domain.OperationTag) RouteRef {
	return RouteRef{GroupID: groupID, Format: format, Model: model, OperationTag: string(op)}
}

// normRouteRef zeroes RouteClassID before map access: the single
// normalization spelling shared by query and publish sites, so a key carrying
// a stale hex can never miss the normalized table.
func normRouteRef(r RouteRef) RouteRef {
	r.RouteClassID = ""
	return r
}

// routeClassHex births the interned per-route hex ONCE per published route
// : steady-state selection borrows RouteDecision.RouteClassID and
// never computes.
func routeClassHex(groupID int64, format string, model string, op domain.OperationTag) string {
	rf, ok := parseRequestFormat(format)
	if !ok || op == "" || !op.Valid() {
		return ""
	}
	id, err := domain.RouteClassID(groupID, rf, model, op)
	if err != nil {
		return ""
	}
	return domain.RouteClassIDHex(id)
}

func parseRequestFormat(s string) (domain.RequestFormat, bool) {
	rf := domain.RequestFormat(s)
	if !rf.Valid() {
		return "", false
	}
	return rf, true
}

func operationTagForFormat(format string) domain.OperationTag {
	return formatSpecs[domain.RequestFormat(format)].operation
}

// RoutingView explicitly holds immutable *StaticView and *DecisionView.
type RoutingView struct {
	generation uint64
	static     *StaticView
	decision   *DecisionView
}

func (v *RoutingView) Generation() uint64          { return v.generation }
func (v *RoutingView) StaticView() *StaticView     { return v.static }
func (v *RoutingView) DecisionView() *DecisionView { return v.decision }
func (v *RoutingView) Groups() map[int64]*groupSnapshot {
	if v == nil || v.static == nil {
		return nil
	}
	return cloneSnapMap(v.static.groups)
}
func (v *RoutingView) ByID() map[int64]*accountSnapshot {
	if v == nil || v.static == nil {
		return nil
	}
	return cloneSnapMap(v.static.byID)
}

// byIDReadOnly / groupsReadOnly 返回内部不可变 map 本身（零拷贝，只读）。
// 架构不变量：已发布静态视图从不原地写（copy-modify-Store；叶子 runtime 计数
// 走原子量），因此包内热路径（per-tick 账号并发同步、per-request 模型列表）
// 可安全只读遍历/单键查。公共 ByID()/Groups() 保留浅拷贝契约（防包外误改，
// red 测试钉住）；此处刻意不返回给包外调用方。
func (v *RoutingView) byIDReadOnly() map[int64]*accountSnapshot {
	if v == nil || v.static == nil {
		return nil
	}
	return v.static.byID
}

func (v *RoutingView) groupsReadOnly() map[int64]*groupSnapshot {
	if v == nil || v.static == nil {
		return nil
	}
	return v.static.groups
}

func (v *RoutingView) Account(id int64) (*accountSnapshot, bool) {
	if v == nil || v.static == nil {
		return nil, false
	}
	return v.static.Account(id)
}

type receiverUpdate struct {
	capacity *accountCapacity
	limit    int
}

type routingPublisher struct {
	mu    sync.Mutex
	sched *Scheduler
	// pending is the staged static root awaiting a paired compile+publish.
	// Control plane only (reload/InvalidateGroup stage, the serial compile
	// lane consumes); guarded by mu. Nil means the published view is current.
	//
	// 账号配置（账号全集/当前出口/批次代号/组级基线）不在这里：它是账号运行时的
	// 事实（scheduler.accounts），不属于路由发布状态。发布器只持 pending 与发布
	// 序列。
	pending      *StaticView
	receivers    []receiverUpdate // pending only; consumed at its first static Store
	requireWhole bool             // survives group stages and draining of the full-stage scope
	install      *resourceInstall // token of the staged BPS configuration, nil if unmanaged
	retryCompile bool             // failed fire: retry on the next trigger, never spin
}

func newRoutingPublisher(s *Scheduler) *routingPublisher { return &routingPublisher{sched: s} }

func (p *routingPublisher) targetLocked() *StaticView {
	if p.pending != nil {
		return p.pending
	}
	if cur := p.sched.view.Load(); cur != nil {
		return cur.static
	}
	return nil
}

func (p *routingPublisher) canCompileLocked(target *StaticView) bool {
	return target != nil && target == p.targetLocked() &&
		(p.install == nil || p.install == p.sched.accounts.install && p.install.ready)
}

// stageLocked records sv as the staged root awaiting a paired compile. The
// published pair is left untouched when complete; otherwise the static root
// is published alone (nil decision, fail-closed) so static faces stay warm
// until the first paired publish. Caller must hold p.mu.
func (p *routingPublisher) stageLocked(sv *StaticView, cfg *accountConfig, receivers []receiverUpdate) {
	// 静默回收可在编译前另取号。冻结本次签发的号，按配置身份等回执。
	if p.sched.cfg.ClientResources != nil {
		sv.version = &staticVersion{resourceGen: cfg.gen}
		p.install = cfg.install
	}
	cur := p.sched.view.Load()
	if cur != nil && cur.static != nil {
		sv.retainDraining(cur.static)
	}
	p.pending, p.receivers = sv, receivers
	if cur == nil || cur.static == nil || cur.decision == nil {
		p.publishInitialStaticLocked(sv)
	}
}

// publishInitialStaticLocked publishes a static-only view (nil decision,
// fail-closed) for initial startup so static faces stay warm until the first
// paired publish. The root must be unpublished; its generation is assigned
// once here and never mutated afterwards. Caller must hold p.mu.
func (p *routingPublisher) publishInitialStaticLocked(sv *StaticView) {
	var gen uint64
	if cur := p.sched.view.Load(); cur != nil {
		gen = cur.generation + 1
	} else {
		gen = 1
	}
	sv.setGeneration(gen)
	p.storeStaticLocked(&RoutingView{generation: gen, static: sv, decision: nil})
}

// Serialize a new static root with local quota reports and their callbacks.
// Same lock order as full-scan retirement; no I/O in this critical section.
func (p *routingPublisher) storeStaticLocked(nv *RoutingView) {
	if h := p.sched.health; h != nil {
		h.publishMu.Lock()
		defer h.publishMu.Unlock()
	}
	// Install the receiving wake bound only once this static publication
	// is irrevocable, before an old lease can see the new root and release.
	if len(p.receivers) != 0 {
		read := p.sched.clusterInputs.wakeCapacity
		for _, update := range p.receivers {
			c := update.capacity
			c.availability.PublishReceiver(c.key, update.limit, read)
		}
		p.receivers = nil
	}
	p.sched.view.Store(nv)
	p.sched.gen.Store(nv.generation)
	p.sched.releaseRecoveredPending(nv.static)
}

// publishPairLocked publishes a matched static+decision pair under one fresh
// generation shared by both roots and the view, then clears the staged root.
// A published root is never mutated: when the staged root is already the
// published static-only root, a fresh wrapper sharing the same immutable
// maps is published instead (leaf pointers identical), otherwise the
// unpublished staged root gets its generation assigned once. Returns the
// published static root for byte-cache identity. Caller must hold p.mu with
// pending == staticView (verified by the compile lane before publishing).
func (p *routingPublisher) publishPairLocked(staticView *StaticView, decisionView *DecisionView) *StaticView {
	cur := p.sched.view.Load()
	var gen uint64
	if cur != nil {
		gen = cur.generation + 1
	} else {
		gen = 1
	}
	if cur != nil && cur.static == staticView {
		next := *staticView
		next.version = &staticVersion{resourceGen: staticView.version.resourceGen}
		staticView = &next
	}
	staticView.setGeneration(gen)
	if decisionView != nil {
		decisionView.generation = gen
	}
	p.storeStaticLocked(&RoutingView{generation: gen, static: staticView, decision: decisionView})
	p.pending = nil
	p.install = nil
	p.requireWhole = false
	return staticView
}

func (p *routingPublisher) publishWithBase(baseGen uint64, baseStatic *StaticView, build func(cur *RoutingView) *DecisionView) bool {
	p.mu.Lock()
	cur := p.sched.view.Load()
	if cur == nil || cur.static == nil || cur.generation != baseGen || cur.static != baseStatic {
		p.mu.Unlock()
		p.sched.RequestCompile()
		return false
	}
	defer p.mu.Unlock()
	p.publishDecisionLocked(cur, build(cur))
	return true
}

func (p *routingPublisher) publishDecisionLocked(cur *RoutingView, newDec *DecisionView) {
	// Decision-only refresh on the same root: the fresh decision gets the new
	// generation once; the published static root is never touched.
	gen := cur.generation + 1
	newDec.generation = gen
	nv := &RoutingView{generation: gen, static: cur.static, decision: newDec}
	p.sched.view.Store(nv)
	p.sched.gen.Store(gen)
}

func (s *Scheduler) PublishDecisionForTest(route RouteRef, decision *RouteDecision) {
	// the publish key stays normalized; the intern is born per route below.
	route = normRouteRef(route)
	// Flush any staged static root through the compile lane first so the
	// test decision pairs with the freshest static root.
	s.publisher.mu.Lock()
	staged := s.publisher.pending != nil
	s.publisher.mu.Unlock()
	if staged {
		s.compileOnce()
	}
	base := s.View()
	if base == nil {
		return
	}
	s.publisher.publishWithBase(base.Generation(), base.StaticView(), func(cur *RoutingView) *DecisionView {
		var routes map[RouteRef]*RouteDecision
		if cur != nil && cur.decision != nil {
			routes = cloneSnapMap(cur.decision.routes)
		} else {
			routes = make(map[RouteRef]*RouteDecision)
		}
		if decision == nil {
			delete(routes, route)
		} else {
			prepared := cloneRouteDecision(decision)
			fill := func(in []CompiledCandidate, lane AttemptLane) []CompiledCandidate {
				out := make([]CompiledCandidate, 0, len(in))
				for _, candidate := range in {
					if account, ok := cur.static.byID[candidate.AccountID]; ok && account != nil {
						facts := buildCandidateFacts([]*accountSnapshot{account}, cur.static.facts, routeKey{format: domain.RequestFormat(route.Format), model: route.Model}, domain.OperationTag(route.OperationTag))
						out = append(out, compileCandidate(facts[0], lane))
					} else {
						candidate.Lane = lane
						out = append(out, candidate)
					}
				}
				return out
			}
			prepared.Format = route.Format
			prepared.RequestedModel = route.Model
			// birth the interned hex once per published route; the query
			// key stays normalized (RouteClassID "").
			prepared.RouteClassID = routeClassHex(route.GroupID, route.Format, route.Model, domain.OperationTag(route.OperationTag))
			prepared.CallerCategory = string(callerKindForFormat(domain.RequestFormat(route.Format)))
			prepared.OperationTag = route.OperationTag
			prepared.Primary = fill(prepared.Primary, AttemptLanePrimary)
			prepared.Explore.Ordered = fill(prepared.Explore.Ordered, AttemptLaneExplore)
			prepared.Degraded = fill(prepared.Degraded, AttemptLaneDegraded)
			routes[route] = prepared
		}
		return &DecisionView{routes: routes}
	})
}

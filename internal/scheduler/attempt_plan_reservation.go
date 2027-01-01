// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"time"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// NewAttemptPlan binds a compiled route to one immutable
// routing root. An exact route miss falls back to the compiled default bucket
// (model ""). The session is a stack value — never boxed.
//
// key-normalized lookup — the query key zeroes RouteClassID before map
// access (the old direct exact-match on the full key including hex is deleted,
// not kept as a fast path). RouteClassID is borrowed from the found
// RouteDecision (the stored per-route field IS the intern); the session never
// computes hex.
func (s *Scheduler) NewAttemptPlan(identity AttemptPlanIdentity, route RouteRef, execution Execution, eligibility Eligibility) (AttemptPlan, error) {
	v := s.view.Load()
	decision, err := v.planRoute(route)
	if err != nil {
		return AttemptPlan{}, err
	}
	identity.RequestedModel = route.Model
	identity.RouteClassID = decision.RouteClassID
	identity.RoutingGeneration = v.generation
	return newSelectSession(identity, decision, execution, eligibility)
}

func (v *RoutingView) planRoute(route RouteRef) (*RouteDecision, error) {
	if v == nil || v.static == nil {
		return nil, ErrGroupNotFound
	}
	if _, ok := v.static.groups[route.GroupID]; !ok {
		return nil, ErrGroupNotFound
	}
	if v.decision == nil {
		// Static faces are warm but the compile lane has not published any
		// decision yet: compile lag, not an unroutable request.
		return nil, ErrPlanNotReady
	}
	decision, ok := v.decision.routes[normRouteRef(route)]
	if !ok && route.Model != "" {
		decision, ok = v.decision.routes[RouteRefForOp(route.GroupID, route.Format, "", domain.OperationTag(route.OperationTag))]
	}
	if !ok || decision == nil {
		return nil, ErrFormatUnavailable
	}
	if _, ok := parseRequestFormat(route.Format); !ok || route.OperationTag == "" {
		return nil, ErrFormatUnavailable
	}
	return decision, nil
}

// Confirm once after the CAS, before writing lastUsed or settling the attempt.
// On a static switch an identical leaf proves capacity continuity. The very
// same immutable decision must still win (including exact-over-default); the
// candidate came from that decision, so no second candidate walk is needed.
func (s *Scheduler) confirmReservation(v *RoutingView, plan *AttemptPlan, a *accountSnapshot) bool {
	if s.reserveHook != nil {
		s.reserveHook()
	}
	current := s.view.Load()
	if current == nil || current.static == nil {
		return false
	}
	if current.static != v.static && (current.static.byID[a.accountID] != a || plan.currentRoute(current) != plan.route) {
		return false
	}
	// A deletion can already be accepted while this same pair is serving.
	return a.reservationOpen()
}

func (a *accountSnapshot) reservationOpen() bool {
	return a.permit.open() && (a.member == nil || !a.member.Closed())
}

// Ordinary failover skips a CAS loser. First admission retries once, then
// checks capacity one last time: a lost CAS alone is not proof of fullness.
func (a *accountSnapshot) tryCapacity(cur, limit, share int64, cluster *clusterView, plan *AttemptPlan, first *FirstReservation, origin *QuotaOrigin) (hinted bool, miss RejectionSet) {
	resource := a.capacity
	var full bool
	for tries := 0; ; tries++ {
		full = cur >= share && (cur >= limit || !concAllows(cluster, resource.key, limit, cur+1))
		if full || tries == 2 {
			break
		}
		// Only carry the hint observed immediately before the winning CAS.
		if first != nil {
			signal := &resource.availability.Signal
			hinted = first.Grant == signal || first.Watch != nil && first.Watch.Won(signal)
		}
		if resource.concurrency.CompareAndSwap(cur, cur+1) {
			return hinted, 0
		}
		if first == nil {
			break
		}
		cur = resource.concurrency.Load()
	}
	// A successor may have filled the shared slot after our precheck. Only
	// an authority still open after the miss can justify a spill or a watch.
	if !a.reservationOpen() {
		return false, RejectStale
	}
	if origin.Due() { // A review candidate never arms a capacity wait.
		return false, RejectHealth
	}
	if first != nil {
		first.noteMiss(plan, resource, int(limit), full)
	}
	return false, RejectBusy
}

// Resolve the original request again, preserving exact-over-default precedence.
func (p *selectSession) currentRoute(v *RoutingView) *RouteDecision {
	if v.static.routeIndex == nil {
		return nil
	}
	ref, ok := v.static.routeIndex.rcRoutes[p.identity.RouteClassID]
	if !ok {
		return nil
	}
	ref.Model = p.identity.RequestedModel
	d, err := v.planRoute(ref)
	if err != nil || d.RouteClassID != p.identity.RouteClassID {
		return nil
	}
	return d
}

// A sibling's static change can open the generation fence. A current global
// account alone does not prove that the previous locator is still routed.
func (p *selectSession) previousStillRouted(v *RoutingView) bool {
	d := p.currentRoute(v)
	if d == nil || p.attemptedCnt == 0 {
		return false
	}
	id := p.attempted[p.attemptedCnt-1]
	return containsCandidateID(d.Primary, id) || containsCandidateID(d.Explore.Ordered, id) || containsCandidateID(d.Degraded, id)
}

// planAllCandidatesNativeContinuation 报告计划的候选车道里的候选是否**全部**原生
// 支持 previous_response_id 的服务端续接。
//
// 语义（与它取代的旧判定逐条等价，除了"通道"换成"能力"）：
//   - 只看计划真正会用的三张表：Primary、Explore.Ordered、Degraded；
//   - 全为真 ⇒ 调用方**不解析**绑定：codex 不写续接绑定，这组请求不可能命中；
//     previous_response_id 留在请求里交给 SDK，续接存储故障时同样放行（不 503）；
//   - 有任何候选为假 ⇒ 调用方照旧先 contResolve（fail-closed：宁可多查一次 Redis、
//     宁可 410/503，也不静默丢上下文）。
//
// 为什么判据是**能力位**而不是通道：旧实现问"是不是 codex 通道"，那在今天就等于
// "能不能续接"。两条轴只是**当前**取值一致——一个未来的 codex 通道类型可以不支持
// 服务端续接（例如换一种上游鉴权方式、读不回 response id）。判据读
// credential.Type.SupportsContinuation（逐 Type caps 的能力列），故这种分化无需
// 改调度层。
//
// 空表按"全部支持"返回 true：没有候选的计划不可能派发（预留必然失败），这一位对它
// 没有意义；反过来返回 false 只会让不可能发生的路径多查一次 Redis。注意这条**只对
// 编译产物**成立——手工拼装的路由决策走的是 RoutingView 上的零值（保守方向），见
// RouteDecision.ContinuationNativeOnly 的注释。
//
// 纯函数 + 显式能力读投影（capable），不是包级可变状态：
//   - 生产唯一调用点是**编译期**（assembleRouteDecision 传
//     credential.Type.SupportsContinuation），结论落在 RouteDecision 的不可变位上；
//   - 测试用它注入"codex 通道但不支持续接"的未来类型替身（capsTable 包私有，
//     跨包注册不了），证明这条判定真的读能力而不是读通道。
func planAllCandidatesNativeContinuation(primary, ordered, degraded []CompiledCandidate, capable func(credential.Type) bool) bool {
	return allCandidateTypes(primary, ordered, degraded, capable)
}

// Compilation and the cold binding check must cover the same three lanes.
func allCandidateTypes(primary, ordered, degraded []CompiledCandidate, capable func(credential.Type) bool) bool {
	for _, cs := range [][]CompiledCandidate{primary, ordered, degraded} {
		for i := range cs {
			if !capable(cs[i].PlanKey.credentialType) {
				return false
			}
		}
	}
	return true
}

// skipContinuationFor 判断一次派发是否**完全跳过**续接解析（不只是"不需要原生续接"）。
//
// 对**表内**类型，语义是两条能力位的合取取反：
//   - 没有原生续接能力（!SupportsContinuation）——"为什么不需要解析"的一半；
//   - 也不吃 c3api 的绑定账本（!UsesStaticKey）——另一半。绑定账本里的 id 由
//     静态 key 通道的响应产生（c3api 为该账号写的 response id），所以只有静态通道
//     类型的 previous_response_id 可能有绑定；codex/bps 的上游 id 不在账本里。
//
// 今天唯一为真的是 BPS（无原生续接、也无账本）。**必须**写成两个能力位的合取，
// 不能写成通道投影（`ChannelOf(t) == ChannelBPS`）：那会把"今天恰好只有 BPS 同时缺
// 这两条"固化成一个通道判定，未来的 codex 通道变体（不支持续接、也不产生账本 id）
// 会被误判成"要解析" ——反过来，任何新增的静态通道类型也会因为通道名不等于 BPS 被
// 误判成"要解析"。能力位是逐 Type 声明的，新增类型必须显式回答这两问。
//
// **表外类型（含 CredentialType == "")必须 fail-closed（返回 false）**，不能靠上面的
// 合取：表外类型两个能力位都是 false ⇒ 合取为 true ⇒ 会把"缺失绑定 ⇒ 410"悄悄变成
// "丢掉 previous_response_id 放行"，方向是 fail-open。这条路径**可达**：
// routing_compiler_candidates.go 的候选过滤只拒 `CredentialType != "" && !Valid()`，
// 空类型模板照常成为候选并产出 Selection。语义与 service/format_gate.go 同一选择
// （"表外历史 credential_type 因此 fail-closed——这是刻意的行为选择"）：
// 不猜未知类型的能力，把请求交给绑定账本，缺失/过期照旧 410 / Redis 故障 503。
//
// 预留装配时写进 Selection.SkipContinuation，数据面只读一位。只有全忙且需要
// 判断能否提前查绑定的冷路径（BindingOnly）才在选中前对各候选复用此判据。
func skipContinuationFor(t credential.Type) bool {
	if !t.Valid() {
		return false // 表外/空类型：不猜能力，交给绑定账本 ⇒ 缺失 410（fail-closed）
	}
	return !t.SupportsContinuation() && !t.UsesStaticKey()
}

// ReserveAttempt applies request-time health, latch, status and
// cluster-concurrency gates to the compiled plan. Candidates carry immutable
// metadata; the only per-candidate request work is O(1) gate checks and the
// single lease CAS. Stale candidates (current planKey mismatch after static
// replacement) are rejected, never leased.
//
// 门禁与 Selection 装配一律读**当前叶**：放行的前提已是"当前视图的逐账号
// planKey == c.PlanKey"，而 planKey 按定义就是门禁与 Selection 所读的全部静态
// 字段——于是对 planKey 覆盖的每个字段，"读当前叶"与"读计划冻结值"恒等；两者
// 的唯一差异恰好落在 payloadKey 上，而那组字段正是要取新值的载荷。
// 实例状态随 A 复用，容量随资源键复用；两者均由当前叶直接引用。
//
// Boundary preserved: the (Selection, Attempt) VALUE shape is
// unchanged — only the session carriage moved from heap box to stack value.
// The session pointer here is a stack pointer that never escapes: ReserveAttempt
// retains nothing across calls.
func (s *Scheduler) ReserveAttempt(plan *AttemptPlan) (*Selection, Attempt, error) {
	if plan == nil || plan.route == nil {
		return nil, Attempt{}, ErrNoAvailable
	}
	return s.reserveOnView(plan, s.view.Load(), nil)
}

// ReservePrevious tries only the last successfully reserved candidate. The
// caller owns release of the previous lease and the decision to retry.
func (s *Scheduler) ReservePrevious(plan *AttemptPlan) (*Selection, Attempt, error) {
	return s.reserveOnView(plan, s.view.Load(), &reservationScan{previous: true})
}

// reserveOnView runs the reservation gates against one already-loaded view.
// A decision-generation mismatch is tolerated only before the plan has ever
// successfully reserved (reservationStarted): the initial reservation lands
// on the current leaves even if a decision-only republish slipped in. Once
// execution started, a decision-only republish invalidates the session. A
// static replacement remains eligible for the existing leaf fence, so
// in-flight plans can move to the current leaf instead of losing their
// fallback tail.
//
// the generation fence consults the session-cached static verdict
// (single fence-site entry) instead of scanning per attempt.
func (s *Scheduler) reserveOnView(plan *AttemptPlan, v *RoutingView, scan *reservationScan) (*Selection, Attempt, error) {
	if plan == nil || plan.route == nil {
		return nil, Attempt{}, ErrNoAvailable
	}
	if v == nil || v.static == nil {
		return nil, Attempt{}, RejectStale
	}
	if plan.reservationStarted && plan.identity.RoutingGeneration != v.generation {
		if !plan.cachedStaticVerdict(v) {
			return nil, Attempt{}, ErrAttemptsExhausted
		}
		if scan != nil && scan.previous && !plan.previousStillRouted(v) {
			return nil, Attempt{}, RejectStale
		}
	}
	instances, cluster := s.clusterInputs.snapshot()
	applyMapping := plan.execution.ApplyModelMapping
	facts := v.static.facts
	// admittedFinance 捕获**本次放行候选**的财务上下文：与准入判定同一次视图
	// 读取（§4.2/§4.6——归属随选中固定，收尾不再 Load/查 owner）。只在谓词真正
	// 放行（占槽成功后）写入，避免被后续 CAS 失败候选污染。
	var admittedFinance domain.SupplierFinance
	var pinned *egressMember
	var cur *accountSnapshot
	var curAv *snapshotStatic
	var admittedOrigin *QuotaOrigin
	var rejected RejectionSet
	var visited, excluded, incompatible int
	var first *FirstReservation
	var entered time.Time
	if scan != nil {
		first = scan.first
		if first != nil && first.Pin == nil && (plan.route.Format == string(domain.FormatOpenAIResponses) || plan.route.Format == string(domain.FormatOpenAIResponsesWS)) {
			entered = first.Entered
		}
	}
	attempt, candidate, err := plan.reserve(scan, func(c CompiledCandidate) (CompiledCandidate, bool) {
		if first != nil && first.Pin != nil {
			pin := first.Pin
			if c.AccountID != pin.AccountID || c.IdentityRevision != pin.IdentityRevision || c.Fingerprint != pin.Fingerprint {
				return c, false
			}
		}
		if plan.excludeUnboundStatic && needsStaticBinding(c.PlanKey.credentialType) {
			return c, false
		}
		visited++
		if c.Leaf == nil || c.Static == nil {
			rejected |= RejectStale
			return c, false
		}
		// attachCompilerFacts indexes only non-nil byID leaves with a static
		// view. One current-root lookup gives both the leaf and its planKey;
		// never lease through the candidate's potentially older leaf.
		fact, ok := facts[c.AccountID]
		a := fact.account
		if !ok || a == nil || fact.planKey != c.PlanKey {
			rejected |= RejectStale
			return c, false
		}
		av := a.static.Load()
		if av == nil || av.tpl == nil {
			rejected |= RejectStale
			return c, false
		}
		// A stale line must neither consume a slot nor subscribe to a busy account.
		if first != nil && first.Pin != nil {
			pinned, ok = av.egressSet.pinned(first.Pin.Egress)
			if !ok {
				rejected |= RejectStale
				return c, false
			}
		}
		// Only current leaves can prove exclusion. Outside candidates offer
		// no evidence about the capabilities of this request's pool.
		scope := plan.eligibility.Scope
		if scope.Mode != domain.TemplateOff && !scope.Allows(av.tpl.ID, c.PlanKey.flags.has(planKeyManagedFiles)) {
			excluded++
			return c, false
		}
		if !av.transport.Supports(plan.eligibility.Required) {
			incompatible++
			return c, false
		}
		// 空地址等原因可使指纹缺失，影响预留但不影响静态能力。
		if c.Fingerprint == "" {
			rejected |= rejectUnknown
			return c, false
		}
		if av.egressSet != nil && !av.egressSet.usable(a.runtime, pinned) {
			rejected |= RejectEgress
			return c, false
		}
		if s.latch != nil && s.latch.IsLatched(av.acc.ID, c.Fingerprint, av.acc.IdentityRevision) {
			rejected |= RejectHealth
			return c, false
		}
		// 默认桶的模型映射和质量键按请求生成；排除不兼容候选后再投影，
		// 健康门与预留结果共用同一份投影。
		c = plan.projectCandidate(c)
		q := c.QualityFor(applyMapping)
		// 健康判决按身份指纹 + K 双维围栏：指纹不匹配的记录不参与判决。
		// c.Fingerprint 在放行后恒等于当前身份指纹——放行前提是
		// planKeyOf(当前) == c.PlanKey，而指纹的每个入参都落在 planKey 内。
		var origin *QuotaOrigin
		if s.health != nil {
			var state HealthState
			state, origin = s.health.reservationHealth(HealthKey{av.acc.ID, q, c.Fingerprint, c.IdentityRevision}, av.acc.FailureEpoch, entered)
			if state != StateReady && !(state == StateProbing && origin.Due() && credential.ChannelOf(av.tpl.CredentialType) == credential.ChannelCodex) {
				rejected |= RejectHealth
				return c, false
			}
		}
		st := a.statePtr()
		if st.status == domain.StatusDisabled {
			rejected |= RejectHealth
			return c, false
		}
		// 供给准入门（spec 2026-10-09 §4.6，I1）：带供应商归属的账号在财务
		// 快照未就绪（或该归属不在快照中）时暂不入调度——拒绝不耗 attempt，
		// 自然落到下一候选；未装配门（关闭态）恒放行（零值财务上下文）。
		// 放行时捕获**同一视图**的归属/分成/代数，随 Selection 携带。
		admittedFin, admitted := s.admitSupplier(av.acc.ID, av.acc.SupplierUserID)
		if !admitted {
			rejected |= RejectSupplier
			return c, false
		}
		// A previous dispatch may have lost its permit between two identical
		// planKeys (I changed and then reverted). Recheck the actual lease,
		// not the locator's older leaf, before reporting any capacity miss.
		if scan != nil && scan.previous && (plan.reserved == nil || plan.reserved.lease.acc.permit != a.permit) {
			rejected |= RejectStale
			return c, false
		}
		if !a.reservationOpen() {
			rejected |= RejectStale
			return c, false
		}
		limit := int64(av.acc.MaxConcurrency)
		share := int64(concShare(int(limit), instances))
		resource := a.capacity
		hinted, miss := a.tryCapacity(resource.concurrency.Load(), limit, share, cluster, plan, first, origin)
		if miss != 0 {
			rejected |= miss
			return c, false
		}
		retrying := hinted || first != nil && first.Watch != nil && first.Watch.Watching(&resource.availability.Signal)
		if retrying {
			resource.availability.BeginRetry(&resource.concurrency, hinted)
		}
		if a.member != nil {
			a.member.Retain()
		}
		accepted := s.confirmReservation(v, plan, a)
		if !accepted && a.member != nil {
			a.member.Release()
		}
		if retrying {
			first.finishRetry(resource, hinted, accepted)
		}
		if !accepted {
			if !retrying {
				resource.availability.Rollback(&resource.concurrency)
			}
			rejected |= RejectStale
			return c, false
		}
		if first != nil && (hinted || first.Watch != nil || first.Grant != nil) {
			first.Reserved = &resource.availability.Signal
		}
		// 使用时刻的观测写：独立原子字上一次 Store（0 alloc）。它不是 accState
		// 的一部分——写 state 要 copy-modify-CAS，复制品取地址（`&next`）逃逸，
		// 每请求多一次堆分配，而这只是管理端展示用的观测值。
		a.runtime.markUsed(s.timeNow())
		admittedFinance = admittedFin
		cur = a
		curAv = av
		admittedOrigin = origin
		return c, true
	})
	if err != nil {
		// 证据只属于本次扫描。空计划、过期叶、可兼容的候选或已发生过预留
		// （包括已放弃的预留）都不能推断为不支持。
		if visited > 0 && excluded+incompatible == visited && !plan.reservationStarted {
			if excluded == visited {
				return nil, Attempt{}, api.ErrTemplateExcluded
			}
			return nil, Attempt{}, api.ErrTransportUnsupported
		}
		if rejected != 0 {
			return nil, Attempt{}, rejected
		}
		return nil, Attempt{}, err
	}
	mapped := candidate.MappedModel
	mappingMode := candidate.MappingMode
	if !applyMapping {
		mapped = candidate.RequestedModel
		mappingMode = domain.ModelMappingModeInvalid
	}
	// 凭据通道在**装配点算一次**（一次 map 查表）：Selection 的续接政策位与
	// claimCodexSession 的分支共用同一个值，热路径不重复查表。
	credCh := credential.ChannelOf(curAv.tpl.CredentialType)
	// bookable 本凭据面能否参与会话簿（codex 后端面 = oauth/pat；平台面 SIWC 与
	// 其它通道都不能）。**只对 codex 通道收窄**：非 codex 类型保持计划原值——它们
	// 既不认领槽位也不用会话簿，这个位对它们没有第二个消费点。
	//
	// 为什么判据在这里而不是代理侧：`internal/proxy` 的凭据类型分支由 AST 门禁禁止，
	// 而"哪种凭据面有会话簿语义"是能力事实（`credential.SupportsConversationBook`）。
	bookable := credCh != credential.ChannelCodex || credential.SupportsConversationBook(curAv.tpl.CredentialType)
	// 唯一可用规格同直连、单项一样，无需选择。多条可用时不能把临时首项
	// 当作派发事实；等代理层处理完等待、转换和重钉后再由 FinalizeEgress 填入。
	client, proxyID := curAv.egress, curAv.acc.ProxyID
	if pinned != nil {
		client, proxyID = pinned.client, &pinned.id
	} else if set := curAv.egressSet; set != nil {
		if len(set.active) == 1 {
			proxyID = &set.members[set.active[0]].id
		} else {
			client, proxyID = nil, nil
		}
	}
	// 契约与内联租约在同一个私有包装中装配。Handle 指向该包装，
	// 对外返回 &selected.Selection，公开契约的副本继续共享同一份释放状态。
	selected := &selection{
		Selection: Selection{
			AccountID: curAv.acc.ID, TemplateID: curAv.tpl.ID, BaseURL: candidate.BaseURL,
			Format: domain.RequestFormat(plan.route.Format), UpstreamKey: curAv.acc.UpstreamKey,
			CredentialType: curAv.tpl.CredentialType, Model: mapped,
			StripImageTools: curAv.tpl.StripImageTools, Upstream: curAv.tpl.Upstream, Ext: curAv.acc.Ext,
			// 传输是**模板原值**（不做归一）：消费方只调 Key()/Name()，Selection 保存
			// 原值才能让"配置写了什么"在响应头/日志里可辨认。
			CodexResponsesTransport: curAv.tpl.CodexResponsesTransport,
			CandidateFingerprint:    candidate.Fingerprint,
			ModelMappingMode:        mappingMode,
			Egress:                  client,
			ProxyID:                 proxyID, // nil = 直连，失败日志不写 proxy_id。
			// 会话路径的账号级事实：快照构建期已定型（同 egress），这里只拷字段。
			CacheDomain:    curAv.cacheDomain,
			InstallationID: curAv.installationID,
			// 会话路径 = 请求想要会话簿 ∧ **本凭据面能参与会话簿**。
			//
			// 第二个合取项是 r8 的收窄点：会话簿只服务 codex 后端面
			// （`credential.SupportsConversationBook` = face == FaceCodexBackend），而
			// SIWC 打平台面（`store=false`）——带对话标识的 SIWC 请求若走会话路径，SDK
			// 会以 `ErrSIWCProfileUnsupported` 拒绝整条连接。判据放在这里（选号侧、逐
			// 类型能力位），而不是身份装配点：`internal/proxy` 由 AST 门禁禁止凭据类型
			// 分支，适配层的同类豁免已随本切片删除（一个判据只有一处）。
			//
			// 非 codex 通道保持计划原值：它们不认领槽位、也不用会话簿，这个位对它们
			// 没有第二条消费点（`conversation_selection_test.go` 钉住 api_key 仍为 true）。
			Conversation: plan.execution.Conversation && bookable,
			// 续接派发政策位（构造期定型，构造期一次赋值）：判据**不是通道**，而是两条
			// 逐 Type 能力位的合取（见 skipContinuationFor 的注释）——"没有原生续接，
			// 也不吃绑定账本"才跳过解析，此时 previous_response_id 原样留给 SDK 丢弃
			// （c3api 不做 body 工作）。
			SkipContinuation: skipContinuationFor(curAv.tpl.CredentialType),
		},
		// 租借同时冻结账号的身份代际 K 与判决代际 E：本次请求的凭据投影
		// （Handle.Credential）与由此产生的一切凭据事件都以它们作来源版本（§3.3b-2 /
		// spec 2026-11-28 §4.7），不再回读"当前"。
		lease: leaseToken{acc: cur, frozen: curAv, quota: admittedOrigin},
		// 载荷摘要与 K/E **同一次视图读取**冻结（spec credential-rotation-propagation
		// §N2）：SDK 侧据此判"凭据材料换代了"（AT 换代也换条目）。绝不在 Credential()
		// 里再读快照——认领之后叶可能被替换，那会让内容与版本分属两代。
		payloadDigest: curAv.payload.payloadDigest,
		// 旧计划可能预留到新叶；只发布决策又不会更换静态视图。
		version: v.static.version,
	}
	// 认领会话（reserve 并发 CAS 已通过、Selection 装配点——**不在 predicate
	// 内**，避免后置校验异常路径泄漏会话）。仅 codex 凭据认领（claimCodexSession
	// 内判定），非 codex → nil。池注册表取自本视图静态根——与门禁 limit 同源。
	//
	// 判据是**收窄后的** `selected.Conversation`（不是 plan.execution.Conversation）：
	// SIWC 请求可能带对话标识，但它的凭据面不能参与会话簿 ⇒ 必须认领槽位（否则
	// 平台面既没有会话簿也没有持久身份）。codex 面不变（Conversation 原值 ⇒ 不认领）。
	slot := -1
	if !selected.Conversation {
		hash, mode := plan.slotChoice()
		selected.session, selected.pool, slot = s.claimCodexSession(v.static.identityPools, curAv.acc.ID, credCh, hash, mode)
	}
	plan.reserved, plan.egressSet = selected, curAv.egressSet
	plan.egressSlot, plan.egressCodex = int16(slot), credCh == credential.ChannelCodex
	// 财务上下文随选中固定（供给准入门放行时同一次视图读取捕获；§4.2/§4.6）：
	// 收尾只按本值落账，不再 Load/查 owner。
	selected.SupplierFinance = admittedFinance
	selected.Handle = selected
	return &selected.Selection, attempt, nil
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"math/bits"
	"slices"
	"sort"
	"strconv"

	"github.com/is7qin/c3api/internal/domain"
)

// selectSession is the stack selection session replacing the heap
// AttemptPlan box outright (single clean mechanism — no dual-track, no flags,
// no fallback path). Each request walks the shared published route through a
// stack value and projects attempt identity on
// demand at settle/arm time instead of storing full-Attempt copies.
//
// Ownership + lifecycle: REQUEST-OWNED stack value — born at select entry
// (Scheduler.NewAttemptPlan), dies at return; passed by value (or
// by stack pointer that never escapes) and never shared across goroutines.
// The interned RouteRef hex is ROUTE-OWNED (borrowed via route.RouteClassID);
// derived settle strings are CALLER-OWNED (born at settle/arm, die at return).
//
// The walk never rewinds. tried[] records its bounded prefix, not a visited
// set: even a full rejection scan deduplicates by immutable lane positions.
// Only attempted[]/attemptIDs[] rewind on abandonment. PreviousAttemptID
// derives from that history with fresh backing, never aliasing session slots.
type selectSession struct {
	identity    AttemptPlanIdentity
	route       *RouteDecision
	execution   Execution
	eligibility Eligibility
	// 当前租约与不可变出口集合一起替换。定型结果保存在该租约的 Selection，
	// 即使计划按值交接，重复定型也不重新取号。
	reserved             *selection
	egressSet            *egressSet
	egressSlot           int16  // -1 无持久槽位；identitypool.MaxSlots = 1024
	preferred            uint16 // physical domain index; the ring caps domains at 32768
	prefixPick           uint16 // promoted Explore.Ordered index + 1; also skip it in fallback
	egressCodex          bool
	excludeUnboundStatic bool // an SDK handled the predecessor without a hard binding
	sampleIdx            int
	walkPos              int
	walkSeg              uint8
	sampleValid          bool
	exploreFirst         bool // sample before serving ranks: elected trial or cold sample in the leading domain
	affinitySet          bool // usable serving domain only; execution.HasAffinity controls explicit slots
	prefixSet            bool
	scanReason           FirstRouteReason // position currently at the gate, never a successful locator
	// hasStaticChange verdict cache — the full-lane scan runs at most
	// once per view generation per session (single fence-site entry via
	// cachedStaticVerdict; steady state never scans).
	staticChecked bool
	staticVerdict bool
	staticGen     uint64
	prefixHash    uint64
	total         int
	tried         [MaxAttemptPlanAccounts]int64
	attempted     [MaxAttemptPlanAccounts]int64
	attemptIDs    [MaxAttemptPlanAccounts]string
	// lastSeg/lastPos locate the last settled candidate inside the immutable
	// route arrays, so CurrentAttempt derives (never carries) the attempt
	// instead of storing a full-Attempt copy. lastValid is cleared by
	// AbandonLastAttempt (abandoned session has no current attempt).
	lastPos      int
	triedCnt     uint8
	attemptedCnt uint8
	ordinal      uint8
	lastSeg      FirstRouteReason
	lastValid    bool
	// reservationStarted is monotonic execution state: set once after the
	// first successful reservation, never cleared (AbandonLastAttempt must
	// not reset it — attemptedCnt rewinds, execution history does not).
	// A decision-generation mismatch is tolerated only before execution
	// starts; afterwards the strict fence applies.
	reservationStarted bool
	// continuationIncompatible 是**构造期定型的只读政策位**：本计划的候选里有人
	// 可能不支持 previous_response_id 服务端续接 ⇒ 续接必须先解析（fail-closed）。
	//
	// 值的来源是 RouteDecision.ContinuationNativeOnly（编译期按逐 Type 能力位算好的
	// 不可变事实）的**取反**，构造期一次赋值，此后本会话不再查视图、不再查能力表：
	// 数据面（proxy）只读这一位，不回调控制面谓词（spec §9：政策构造期定型）。
	//
	// 取反不是笔误：路由位是肯定式的（"全都原生支持"），为了让它的零值落在保守
	// 方向（详见 RouteDecision.ContinuationNativeOnly 的注释）；计划位保持调用方
	// 读得懂的否定式（"有人可能不支持 ⇒ 要解析"）。两者只在这一处换向。
	continuationIncompatible bool
	firstReason              FirstRouteReason
}

// FirstRouteReason identifies the winning fragment of the first reservation.
// It describes the walk, not why another candidate was rejected.
type FirstRouteReason uint8

const (
	FirstRouteNone FirstRouteReason = iota
	FirstRoutePinned
	FirstRoutePrimaryAffinity
	FirstRoutePrimaryRank
	FirstRoutePrimarySpill
	FirstRouteExploreTrial
	FirstRouteExploreColdAffinity
	FirstRouteExploreColdPrefix
	FirstRouteExploreCold
	FirstRouteExploreSpill
	FirstRouteDegraded
)

// Preferred reports an actual soft-domain hit, never a trial or hard pin.
func (r FirstRouteReason) Preferred() bool {
	return r == FirstRoutePrimaryAffinity || r == FirstRouteExploreColdAffinity
}

// FirstRouteReason survives retries but not abandonment of ordinal one.
func (p *selectSession) FirstRouteReason() FirstRouteReason {
	if p == nil {
		return FirstRouteNone
	}
	return p.firstReason
}

// ContinuationIncompatible 报告续接解析是否必须执行。nil / 未绑定路由的计划按
// **保守方向**返回 true：没有候选信息时不能断言"全都支持续接"，宁可 fail-closed。
func (p *selectSession) ContinuationIncompatible() bool {
	return p == nil || p.route == nil || p.continuationIncompatible
}

// AttemptPlan is the request-owned selection session, passed by value.
type AttemptPlan = selectSession

func normalizeMaxAttempts(n uint8) uint8 {
	if n == 0 || n > MaxAttemptPlanAccounts {
		return MaxAttemptPlanAccounts
	}
	return n
}

// newSelectSession fixes the weighted sample and serving-domain preference
// once. Only an elected trial can lead Primary. With no Primary, Explore
// serves instead. Degraded never participates in the soft preference.
func newSelectSession(identity AttemptPlanIdentity, decision *RouteDecision, execution Execution, eligibility Eligibility) (selectSession, error) {
	if decision == nil {
		return selectSession{}, &InvalidRouteDecisionError{Field: "decision", Index: -1}
	}
	if !decision.validated {
		if err := validateRouteDecision(decision); err != nil {
			return selectSession{}, err
		}
	}
	execution.MaxAttempts = normalizeMaxAttempts(execution.MaxAttempts)
	p := selectSession{
		identity: identity, route: decision, execution: execution, eligibility: eligibility,
		// 政策位在构造期一次定型（拷贝编译期结论并换向，不新增查表）：见字段注释。
		continuationIncompatible: !decision.ContinuationNativeOnly,
	}
	if execution.HasAffinity {
		if domain, ok := decision.preferredDomain(execution.AffinityHash); ok {
			p.preferred, p.affinitySet = uint16(domain), true
		}
	}
	if len(decision.Explore.Ordered) > 0 && decision.Explore.Total > 0 && len(decision.Explore.Cumulative) == len(decision.Explore.Ordered) {
		ticket := exploreHashForPlan(identity, 0) % decision.Explore.Total
		idx := exploreIndex(decision.Explore.Cumulative, ticket)
		if idx >= 0 && idx < len(decision.Explore.Ordered) {
			p.sampleIdx, p.sampleValid = idx, true
		}
	}
	// Elect a single trial without changing the request's weighted sample.
	// In a cold plan Explore is the serving lane, not an active trial.
	if p.sampleValid {
		switch {
		case len(decision.Primary) == 0:
			p.exploreFirst = !p.affinitySet || decision.exploreDomain(p.sampleIdx) == int(p.preferred)
		case decision.Explore.ExploreBP > 0:
			p.exploreFirst = laneHashForPlan(identity)%10000 < uint64(decision.Explore.ExploreBP)
		}
	}
	p.walkSeg = walkPrimary
	if p.affinitySet {
		p.walkSeg = walkPreferred
		p.walkPos = decision.firstInDomain(int(p.preferred))
	}
	if p.exploreFirst {
		p.walkSeg = walkSample
	}
	p.total = len(decision.Primary) + len(decision.Explore.Fallback) + len(decision.Degraded)
	if p.sampleValid {
		p.total++
	}
	return p, nil
}

func exploreIndex(cumulative []uint64, ticket uint64) int {
	return sort.Search(len(cumulative), func(i int) bool { return cumulative[i] > ticket })
}

// PreferPrefix accepts one hint on a fresh Responses plan. triedCnt survives
// both rejected candidates and abandoned reservations. Zero is a valid hash.
func PreferPrefix(p *AttemptPlan, hash uint64) {
	if p == nil || p.route == nil || p.route.Format != string(domain.FormatOpenAIResponses) ||
		p.total == 0 || p.triedCnt != 0 || p.reservationStarted || p.prefixSet ||
		p.execution.HasAffinity || p.execution.Conversation {
		return
	}
	p.prefixHash, p.prefixSet = hash, true
	d := p.route
	if !d.validated || !d.prefixEligible || len(d.Primary) != 0 || !p.sampleValid || len(d.Explore.Ordered) <= 1 {
		return
	}
	// Keep the request's original weighted sample as the immediate fallback.
	ticket, _ := bits.Mul64(hash, d.Explore.Total)
	if idx := exploreIndex(d.Explore.Cumulative, ticket); idx != p.sampleIdx {
		p.prefixPick = uint16(idx + 1)
		p.walkSeg = walkPrefix
	}
}

type slotPreference uint8

const (
	slotRotate slotPreference = iota
	slotExplicit
	slotPrefix
)

func (p *selectSession) slotChoice() (uint64, slotPreference) {
	if p.execution.HasAffinity {
		return p.execution.AffinityHash, slotExplicit
	}
	if p.prefixSet {
		return p.prefixHash, slotPrefix
	}
	return 0, slotRotate
}

// A locator always indexes the original lane, including Explore.Ordered
// (not its fallback permutation). A hard pin only overrides the public reason.
// Borrow a read-only entry. Only the request-local copy may be projected.
func (p *selectSession) candidateAt(seg FirstRouteReason, pos int) (*CompiledCandidate, bool) {
	var lane []CompiledCandidate
	switch seg {
	case FirstRoutePrimaryAffinity, FirstRoutePrimaryRank, FirstRoutePrimarySpill:
		lane = p.route.Primary
	case FirstRouteExploreTrial, FirstRouteExploreColdAffinity, FirstRouteExploreColdPrefix, FirstRouteExploreCold, FirstRouteExploreSpill:
		lane = p.route.Explore.Ordered
	case FirstRouteDegraded:
		lane = p.route.Degraded
	}
	if pos < 0 || pos >= len(lane) {
		return nil, false
	}
	return &lane[pos], true
}

const (
	walkDone uint8 = iota
	walkPrefix
	walkSample
	walkPreferred
	walkPrimary
	walkFallback
	walkDegraded
)

// nextPosition walks a single, non-rewinding order. The preferred chain
// contains only the serving lane. Its members, the original sample and an
// optional prefix promotion are excluded structurally from the linear tail.
func (p *selectSession) nextPosition(stopBeforeSpill bool) (FirstRouteReason, int) {
	d := p.route
	cold := len(d.Primary) == 0
	for {
		pos := p.walkPos
		switch p.walkSeg {
		case walkPrefix:
			p.walkSeg = walkSample
			return FirstRouteExploreColdPrefix, int(p.prefixPick) - 1
		case walkSample:
			p.walkSeg = walkPrimary
			if p.affinitySet {
				p.walkSeg = walkPreferred
			}
			if !cold {
				return FirstRouteExploreTrial, p.sampleIdx
			}
			if p.affinitySet {
				return FirstRouteExploreColdAffinity, p.sampleIdx
			}
			p.walkSeg = walkFallback
			return FirstRouteExploreCold, p.sampleIdx
		case walkPreferred:
			if pos < 0 {
				if stopBeforeSpill {
					return FirstRouteNone, 0
				}
				p.walkSeg, p.walkPos = walkPrimary, 0
				continue
			}
			p.walkPos = d.nextInDomain(pos)
			if !cold {
				return FirstRoutePrimaryAffinity, pos
			}
			idx := int(d.Explore.Fallback[pos])
			if idx != p.sampleIdx {
				return FirstRouteExploreColdAffinity, idx
			}
		case walkPrimary:
			if pos < len(d.Primary) {
				p.walkPos++
				if !p.affinitySet {
					return FirstRoutePrimaryRank, pos
				}
				if d.servingDomain(pos) != int(p.preferred) {
					return FirstRoutePrimarySpill, pos
				}
				continue
			}
			p.walkSeg, p.walkPos = walkFallback, 0
			if p.sampleValid && !p.exploreFirst {
				if cold {
					return FirstRouteExploreCold, p.sampleIdx
				}
				return FirstRouteExploreSpill, p.sampleIdx
			}
		case walkFallback:
			if pos >= len(d.Explore.Fallback) {
				p.walkSeg, p.walkPos = walkDegraded, 0
				continue
			}
			p.walkPos++
			idx := int(d.Explore.Fallback[pos])
			if idx == p.sampleIdx || idx+1 == int(p.prefixPick) {
				continue
			}
			if !cold {
				return FirstRouteExploreSpill, idx
			}
			if !p.affinitySet || d.servingDomain(pos) != int(p.preferred) {
				return FirstRouteExploreCold, idx
			}
		case walkDegraded:
			if pos >= len(d.Degraded) {
				return FirstRouteNone, 0
			}
			p.walkPos++
			return FirstRouteDegraded, pos
		default:
			return FirstRouteNone, 0
		}
	}
}

func (p *selectSession) next(stopBeforeSpill bool) (*CompiledCandidate, FirstRouteReason, int, bool) {
	if p == nil || p.route == nil {
		return nil, FirstRouteNone, 0, false
	}
	seg, pos := p.nextPosition(stopBeforeSpill)
	c, ok := p.candidateAt(seg, pos)
	if ok && p.triedCnt < MaxAttemptPlanAccounts {
		p.tried[p.triedCnt] = c.AccountID
		p.triedCnt++
	}
	return c, seg, pos, ok
}

func (p *selectSession) projectCandidate(c CompiledCandidate) CompiledCandidate {
	if c.RequestedModel == "" && p.identity.RequestedModel != "" {
		p.projectDefault(&c)
	}
	return c
}

// Only the default bucket needs request-specific fields. Work on the local
// copy, never on the compiled route shared by other requests.
func (p *selectSession) projectDefault(c *CompiledCandidate) {
	c.RequestedModel = p.identity.RequestedModel
	c.MappedModel = c.RequestedModel
	c.MappingMode = domain.ModelMappingModeInvalid
	if c.Static != nil && c.Static.tpl != nil {
		c.MappedModel, c.MappingMode = domain.MapModelEntry(c.Static.tpl, c.RequestedModel)
	}
	format := domain.RequestFormat(p.route.Format)
	op := domain.OperationTag(p.route.OperationTag)
	c.Quality = qualityClassHexForWithOp(format, c.MappedModel, op)
	c.QualityRaw = c.Quality
	if c.MappedModel != c.RequestedModel {
		c.QualityRaw = qualityClassHexForWithOp(format, c.RequestedModel, op)
	}
}

func (p selectSession) Identity() AttemptPlanIdentity { return p.identity }

func (p *selectSession) hasStaticChange(v *RoutingView) bool {
	if v == nil || v.static == nil {
		return false
	}
	check := func(c CompiledCandidate) bool {
		if c.Leaf == nil {
			return false
		}
		if v.static.byID[c.AccountID] == nil {
			return true
		}
		// 判据同预留路径：读视图发布时预计算的逐账号 planKey，不现算摘要。
		fact, ok := v.static.facts[c.AccountID]
		if !ok {
			return true
		}
		return fact.planKey != c.PlanKey
	}
	if slices.ContainsFunc(p.route.Primary, check) {
		return true
	}
	if slices.ContainsFunc(p.route.Explore.Ordered, check) {
		return true
	}
	return slices.ContainsFunc(p.route.Degraded, check)
}

// cachedStaticVerdict is the SINGLE fence-site entry for the static-change
// scan: the full-lane scan body is unchanged, but it runs at most
// once per view generation per session and its verdict is cached. Steady
// state (generation match) never scans — contributes zero bytes.
func (p *selectSession) cachedStaticVerdict(v *RoutingView) bool {
	if v != nil && p.staticChecked && p.staticGen == v.generation {
		return p.staticVerdict
	}
	verdict := p.hasStaticChange(v)
	if v != nil {
		p.staticGen = v.generation
	}
	p.staticVerdict, p.staticChecked = verdict, true
	return verdict
}

// CurrentAttempt derives (never carries) the current attempt from the
// rewindable history tail plus the locator recorded at settle time. The
// derivation reproduces the settled Attempt bit-for-bit: candidate fields
// come from the immutable route arrays, identity from the formulaic
// reqID:ordinal derivation, prev linkage fresh-backed. Test and seam use
// only — production threads the settled Attempt values instead, so no hot
// path value-returns a derived Attempt.
func (p selectSession) CurrentAttempt() (Attempt, bool) {
	if p.attemptedCnt == 0 {
		return Attempt{}, false
	}
	entry, ok := p.previousCandidate()
	if !ok {
		// An abandoned reserve can leave history without a current attempt.
		return Attempt{}, true
	}
	c := p.projectCandidate(*entry)
	top := p.attemptedCnt - 1
	var prevID string
	var prevAcc int64
	hasPrev := p.attemptedCnt >= 2
	if hasPrev {
		prevID, prevAcc = p.attemptIDs[top-1], p.attempted[top-1]
	}
	return p.buildAttempt(&c, p.ordinal, p.attemptIDs[top], prevID, prevAcc, hasPrev), true
}

// AbandonLastAttempt refunds the most recent reservation that was never
// dispatched. History and ordinal rewind, but the cursor stays advanced.
func (p *selectSession) AbandonLastAttempt() {
	if p == nil || p.attemptedCnt == 0 {
		return
	}
	p.attemptedCnt--
	p.ordinal--
	if p.ordinal == 0 {
		p.firstReason = FirstRouteNone
	}
	p.attempted[p.attemptedCnt] = 0
	p.attemptIDs[p.attemptedCnt] = ""
	p.lastValid = false
	p.reserved, p.egressSet, p.egressSlot, p.egressCodex = nil, nil, -1, false
}

// deriveAttemptID projects attempt identity formulaically at settle/arm time
// (relocated with zero elimination credit): reqID:ordinal, or
// attempt-N when the request carries no ID. No fmt — plain concat reproduces
// the old Sprintf branches byte-for-byte.
func deriveAttemptID(requestID string, ordinal uint8) string {
	n := strconv.FormatUint(uint64(ordinal), 10)
	if requestID != "" {
		return requestID + ":" + n
	}
	return "attempt-" + n
}

// buildAttempt is the single settle/arm construction site: the
// returned Attempt/Selection VALUE shape at the boundary is preserved, only
// its construction moved from per-attempt store to settle-derive. Prev
// linkage gets FRESH backing per derived pointer (copied out of the session
// history into caller-owned storage, never aliasing session slots), so a
// later AbandonLastAttempt cannot corrupt an outstanding Attempt. The
// Validate contract holds by construction: nil PreviousAttemptID for ordinal
// 1, required non-empty beyond.
func (p *selectSession) buildAttempt(c *CompiledCandidate, ordinal uint8, attemptID string, prevID string, prevAcc int64, hasPrev bool) Attempt {
	var prev *string
	var prevAccount *int64
	if hasPrev {
		id := prevID
		ac := prevAcc
		prev = &id
		prevAccount = &ac
	}
	mapped := c.MappedModel
	if !p.execution.ApplyModelMapping {
		mapped = c.RequestedModel
	}
	quality := c.QualityFor(p.execution.ApplyModelMapping)
	return Attempt{
		AttemptID: attemptID, RouteClassID: p.route.RouteClassID,
		QualityClassID: quality, CandidateFingerprint: c.Fingerprint,
		TemplateID: c.TemplateID, AccountID: c.AccountID,
		RequestedModel: c.RequestedModel, MappedModel: mapped, Lane: c.Lane,
		Ordinal: ordinal, RoutingGeneration: p.identity.RoutingGeneration,
		IdentityRevision:  c.IdentityRevision,
		PreviousAttemptID: prev, PreviousAccountID: prevAccount,
		CallerCategory: p.route.CallerCategory, OperationTag: p.route.OperationTag,
	}
}

// previousCandidate reads the last successful locator, independent of how many
// candidates the ordinary walk has rejected since then.
func (p *selectSession) previousCandidate() (*CompiledCandidate, bool) {
	if p == nil || p.route == nil || !p.lastValid || p.attemptedCnt == 0 {
		return nil, false
	}
	c, ok := p.candidateAt(p.lastSeg, p.lastPos)
	return c, ok && c.AccountID == p.attempted[p.attemptedCnt-1]
}

// A nil scan is ordinary failover. First admission may stop before spill, while
// a repeat visits one position without advancing the walk or touching tried.
type reservationScan struct {
	first    *FirstReservation
	previous bool
}

// reserve settles only the projected candidate returned by a successful gate.
// Pass it by value: the callback must not mutate the published route or retain
// a pointer to a per-candidate scratch copy.
func (p *selectSession) reserve(scan *reservationScan, reserve func(CompiledCandidate) (CompiledCandidate, bool)) (Attempt, CompiledCandidate, error) {
	if p.total == 0 {
		return Attempt{}, CompiledCandidate{}, RejectEmpty
	}
	if p.ordinal >= p.execution.MaxAttempts {
		return Attempt{}, CompiledCandidate{}, ErrAttemptsExhausted
	}
	previous := scan != nil && scan.previous
	for {
		var entry *CompiledCandidate
		var ok bool
		seg, pos := p.lastSeg, p.lastPos
		if previous {
			entry, ok = p.previousCandidate()
		} else {
			entry, seg, pos, ok = p.next(scan != nil && scan.first != nil && scan.first.PreferredBusy)
		}
		if !ok {
			return Attempt{}, CompiledCandidate{}, ErrAttemptsExhausted
		}
		p.scanReason = seg
		c, ok := reserve(*entry)
		if !ok {
			if previous {
				return Attempt{}, CompiledCandidate{}, ErrAttemptsExhausted
			}
			continue
		}
		ordinal := p.ordinal + 1
		attemptID := deriveAttemptID(p.identity.RequestID, ordinal)
		var prevID string
		var prevAcc int64
		hasPrev := p.attemptedCnt > 0
		if hasPrev {
			prevID, prevAcc = p.attemptIDs[p.attemptedCnt-1], p.attempted[p.attemptedCnt-1]
		}
		p.attempted[p.attemptedCnt] = c.AccountID
		p.attemptIDs[p.attemptedCnt] = attemptID
		p.ordinal = ordinal
		p.attemptedCnt++
		p.lastSeg, p.lastPos, p.lastValid = seg, pos, true
		if ordinal == 1 {
			p.firstReason = seg
			if scan != nil && scan.first != nil && scan.first.Pin != nil {
				p.firstReason = FirstRoutePinned
				p.walkSeg = walkDone // no alternate identity; the successful locator stays valid
			}
		}
		p.reservationStarted = true
		return p.buildAttempt(&c, ordinal, attemptID, prevID, prevAcc, hasPrev), c, nil
	}
}

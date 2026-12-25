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
// Retained load-bearing split: tried[] is the never-rewound scan-dedup (the
// old emitted[] role — rejects stay marked, AbandonLastAttempt never rewinds
// it) while attempted[]/attemptIDs[] is the rewindable reservation history
// (abandon rewinds the attempted side only). PreviousAttemptID linkage derives
// from the rewindable history with FRESH backing per derived pointer, never
// aliasing session slots.
type selectSession struct {
	identity    AttemptPlanIdentity
	route       *RouteDecision
	execution   Execution
	eligibility Eligibility
	// 当前租约与不可变出口集合一起替换。定型结果保存在该租约的 Selection，
	// 即使计划按值交接，重复定型也不重新取号。
	reserved             *selection
	egressSet            *egressSet
	egressSlot           int16 // -1 无持久槽位；identitypool.MaxSlots = 1024
	egressCodex          bool
	excludeUnboundStatic bool // an SDK handled the predecessor without a hard binding
	sampleValid          bool
	// exploreFirst is the per-request lane decision (charter):
	// true serves the explore sample before Primary, false Primary first.
	// primaryServed tracks the primary lane inside the walk so the
	// explore-first chain runs sample → primary → fallback → degraded
	// exactly once per affinity phase. Stack scalars, zero heap.
	exploreFirst  bool
	primaryServed bool
	walkSeg       uint8
	sampleIdx     int
	walkPos       int
	affinitySet   bool // usable ring preference only; execution.HasAffinity controls explicit slots
	affinPhase    uint8
	prefixSet     bool
	prefixPick    uint16 // pending Explore.Ordered index + 1 (compiler caps the table at 65535)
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
	lastSeg      uint8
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

// newSelectSession binds an identity to one compiled route: primary order,
// then the deterministic explore sample followed by the complete fallback
// tail, then degraded — unless the compiled exploration share elects
// explore-first for this request (laneHashForPlan % 10000 < ExploreBP), in
// which case the sample leads and Primary follows. Stack value, zero heap;
// no per-request slices/maps; the overflow tail is walked lazily and never
// truncated.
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
		_, p.affinitySet = decision.CacheDomainRing.Lookup(execution.AffinityHash)
	}
	if len(decision.Explore.Ordered) > 0 && decision.Explore.Total > 0 && len(decision.Explore.Cumulative) == len(decision.Explore.Ordered) {
		ticket := exploreHashForPlan(identity, 0) % decision.Explore.Total
		idx := exploreIndex(decision.Explore.Cumulative, ticket)
		if idx >= 0 && idx < len(decision.Explore.Ordered) {
			p.sampleIdx, p.sampleValid = idx, true
		}
	}
	// Steady-state exploration share: one lane draw per request at session
	// construction (re-rolling per attempt would break the deterministic
	// failover walk order and the tried[] dedup). No Primary → explore-first
	// (cold start unchanged — the primary lane is empty either way); no
	// sample or unset share → primary-first.
	if p.sampleValid {
		switch {
		case len(decision.Primary) == 0 || decision.Explore.ExploreBP >= 10000:
			p.exploreFirst = true
		case decision.Explore.ExploreBP > 0:
			p.exploreFirst = laneHashForPlan(identity)%10000 < uint64(decision.Explore.ExploreBP)
		}
	}
	if p.exploreFirst {
		p.walkSeg = 1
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

func (p *selectSession) domainOf(id int64) string {
	d, _ := cacheDomainAccountDomain(p.route.CacheDomainAccounts, id)
	return d
}

// resetWalk re-arms the lane walk for an affinity phase: the explore-first
// lane decision applies per phase, so both the preferred-domain sweep and
// the spill sweep lead with the same lane.
func (p *selectSession) resetWalk() {
	p.walkSeg, p.walkPos = 0, 0
	p.primaryServed = false
	if p.exploreFirst {
		p.walkSeg = 1
	}
}

// candidateAt fetches the candidate at one walk position without advancing
// any cursor: the single fetch site shared by next() and the CurrentAttempt
// locator derivation, so the two can never diverge.
func (p *selectSession) candidateAt(seg uint8, pos int) (CompiledCandidate, bool) {
	switch seg {
	case 0:
		if pos < 0 || pos >= len(p.route.Primary) {
			return CompiledCandidate{}, false
		}
		return p.route.Primary[pos], true
	case 1:
		if !p.sampleValid || pos < 0 || pos >= len(p.route.Explore.Ordered) {
			return CompiledCandidate{}, false
		}
		return p.route.Explore.Ordered[pos], true
	case 2:
		if pos < 0 || pos >= len(p.route.Explore.Fallback) {
			return CompiledCandidate{}, false
		}
		idx := p.route.Explore.Fallback[pos]
		if int(idx) >= len(p.route.Explore.Ordered) {
			return CompiledCandidate{}, false
		}
		c := p.route.Explore.Ordered[idx]
		if p.sampleValid && c.AccountID == p.route.Explore.Ordered[p.sampleIdx].AccountID {
			return CompiledCandidate{}, false
		}
		return c, true
	case 3:
		if pos < 0 || pos >= len(p.route.Degraded) {
			return CompiledCandidate{}, false
		}
		return p.route.Degraded[pos], true
	}
	return CompiledCandidate{}, false
}

// next returns the next compiled candidate in virtual order, honouring the
// affinity phases without allocation. Skips the sampled ID inside fallback.
// Return the locator with the candidate; scanning alone must not change
// CurrentAttempt, even when every remaining candidate is rejected. A stop
// applies only at the phase boundary, never before an untried preferred sibling.
func (p *selectSession) next(stopBeforeSpill bool) (CompiledCandidate, uint8, int, bool) {
	if p == nil || p.route == nil {
		return CompiledCandidate{}, 0, 0, false
	}
	// borrow the preferred domain per next() call from the route-owned
	// ring (string header only, zero heap) instead of a stored heap string.
	preferredDom := ""
	if p.affinitySet {
		dom, ok := p.route.CacheDomainRing.Lookup(p.execution.AffinityHash)
		if !ok {
			return CompiledCandidate{}, 0, 0, false
		}
		preferredDom = dom
	}
	for {
		if p.affinitySet && p.affinPhase > 1 {
			return CompiledCandidate{}, 0, 0, false
		}
		if !p.affinitySet && p.walkSeg > 3 {
			return CompiledCandidate{}, 0, 0, false
		}
		if p.affinitySet && p.walkSeg > 3 {
			if stopBeforeSpill && p.affinPhase == 0 {
				return CompiledCandidate{}, 0, 0, false
			}
			p.affinPhase++
			if p.affinPhase > 1 {
				return CompiledCandidate{}, 0, 0, false
			}
			p.resetWalk()
			continue
		}
		var c CompiledCandidate
		var ok bool
		var seg uint8
		var pos int
		switch p.walkSeg {
		case 0:
			if p.walkPos < len(p.route.Primary) {
				if c, ok = p.candidateAt(0, p.walkPos); !ok {
					p.primaryServed = true
					if p.exploreFirst {
						p.walkSeg, p.walkPos = 2, 0
					} else {
						p.walkSeg, p.walkPos = 1, 0
					}
					continue
				}
				seg, pos = 0, p.walkPos
				p.walkPos++
			} else {
				p.primaryServed = true
				if p.exploreFirst {
					p.walkSeg, p.walkPos = 2, 0
				} else {
					p.walkSeg, p.walkPos = 1, 0
				}
				continue
			}
		case 1:
			seg, pos = 1, p.sampleIdx
			if p.prefixPick != 0 {
				// Leave segment 1 armed for the sample. The promoted account
				// enters tried[0], so its later fallback entry is always skipped.
				pos = int(p.prefixPick) - 1
				p.prefixPick = 0
			} else if p.exploreFirst && !p.primaryServed {
				p.walkSeg, p.walkPos = 0, 0
			} else {
				p.walkSeg, p.walkPos = 2, 0
			}
			c, ok = p.candidateAt(seg, pos)
		case 2:
			if p.walkPos < len(p.route.Explore.Fallback) {
				if c, ok = p.candidateAt(2, p.walkPos); !ok {
					p.walkPos++
					continue
				}
				seg, pos = 2, p.walkPos
				p.walkPos++
			} else {
				p.walkSeg, p.walkPos = 3, 0
				continue
			}
		case 3:
			if p.walkPos < len(p.route.Degraded) {
				if c, ok = p.candidateAt(3, p.walkPos); !ok {
					p.walkSeg = 4
					continue
				}
				seg, pos = 3, p.walkPos
				p.walkPos++
			} else {
				p.walkSeg = 4
				continue
			}
		}
		if !ok {
			continue
		}
		if p.affinitySet {
			want := p.domainOf(c.AccountID) == preferredDom
			if (p.affinPhase == 0) != want {
				continue
			}
		}
		duplicate := false
		for i := uint8(0); i < p.triedCnt; i++ {
			if p.tried[i] == c.AccountID {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if p.triedCnt < MaxAttemptPlanAccounts {
			p.tried[p.triedCnt] = c.AccountID
			p.triedCnt++
		}
		return c, seg, pos, true
	}
}

func (p *selectSession) projectCandidate(c CompiledCandidate) CompiledCandidate {
	if c.RequestedModel != "" || p.identity.RequestedModel == "" {
		return c
	}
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
	return c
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
	c, ok := p.previousCandidate()
	if !ok {
		// An abandoned reserve can leave history without a current attempt.
		return Attempt{}, true
	}
	c = p.projectCandidate(c)
	top := p.attemptedCnt - 1
	var prevID string
	var prevAcc int64
	hasPrev := p.attemptedCnt >= 2
	if hasPrev {
		prevID, prevAcc = p.attemptIDs[top-1], p.attempted[top-1]
	}
	return p.buildAttempt(c, p.ordinal, p.attemptIDs[top], prevID, prevAcc, hasPrev), true
}

// AbandonLastAttempt refunds the most recent reservation that was never
// dispatched. The scan is not rewound: tried dedup and the walk cursor stand,
// only the attempted side (history, ordinal, current locator) rewinds.
func (p *selectSession) AbandonLastAttempt() {
	if p == nil || p.attemptedCnt == 0 {
		return
	}
	p.attemptedCnt--
	p.ordinal--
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
func (p *selectSession) buildAttempt(c CompiledCandidate, ordinal uint8, attemptID string, prevID string, prevAcc int64, hasPrev bool) Attempt {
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
func (p *selectSession) previousCandidate() (CompiledCandidate, bool) {
	if p == nil || p.route == nil || !p.lastValid || p.attemptedCnt == 0 {
		return CompiledCandidate{}, false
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
		var c CompiledCandidate
		var ok bool
		seg, pos := p.lastSeg, p.lastPos
		if previous {
			c, ok = p.previousCandidate()
		} else {
			c, seg, pos, ok = p.next(scan != nil && scan.first != nil && scan.first.PreferredBusy)
		}
		if !ok {
			return Attempt{}, CompiledCandidate{}, ErrAttemptsExhausted
		}
		c, ok = reserve(c)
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
		p.reservationStarted = true
		return p.buildAttempt(c, ordinal, attemptID, prevID, prevAcc, hasPrev), c, nil
	}
}

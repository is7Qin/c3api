// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/identitypool"
)

// Stage-built route index (v5 §4/C2): maps events to affected routes so scoped
// fires name exactly the routes a full recompile would visit. Owner: compile
// lane. Lifecycle: born at stage (attached to the staged root), dies with the
// superseded root, read-only between.

// compileRouteIndex maps events to affected routes: groups → routes (§4
// group→routes index), quality-hex → route (lane-local quality diffs),
// model → routes (lane-local price diffs). setup/steady-state boundary: the
// index is built at STAGE/setup; steady-state fires only borrow, never
// rebuild.
type compileRouteIndex struct {
	groupRoutes map[int64][]RouteRef
	rcRoutes    map[string]RouteRef
	modelRoutes map[string][]RouteRef
	totalRoutes int
}

// buildRouteIndex enumerates groupSnapshot.routes with the exact bridge the
// full compiler uses (routeKey→RouteRef via op mapping incl. images fan-out +
// normRouteRef zeroing), so scoped resolution names exactly the routes a full
// recompile would visit.
func buildRouteIndex(groups map[int64]*groupSnapshot) *compileRouteIndex {
	idx := &compileRouteIndex{
		groupRoutes: make(map[int64][]RouteRef),
		rcRoutes:    make(map[string]RouteRef),
		modelRoutes: make(map[string][]RouteRef),
	}
	for gid, gs := range groups {
		if gs == nil {
			continue
		}
		for rk := range gs.routes {
			for _, op := range operationTagsForFormat(rk.format) {
				rr := canonicalRouteRefWithOp(gid, rk, op)
				key := normRouteRef(rr)
				idx.groupRoutes[gid] = append(idx.groupRoutes[gid], key)
				if rr.RouteClassID != "" {
					idx.rcRoutes[rr.RouteClassID] = key
				}
				idx.modelRoutes[rk.model] = append(idx.modelRoutes[rk.model], key)
				idx.totalRoutes++
			}
		}
	}
	return idx
}

// A staged root owns its indexes and shares the effective limit with its pool.
// Standalone compiler inputs have no dispatch handoff.
func newStaticView(groups map[int64]*groupSnapshot, byID map[int64]*accountSnapshot, pools *identitypool.Registry, dispatch *groupedDispatch) *StaticView {
	sv := &StaticView{groups: groups, byID: byID, identityPools: pools, routeIndex: buildRouteIndex(groups)}
	sv.facts, sv.bindings = freezeAccounts(byID, dispatch)
	return sv
}

func freezeAccounts(byID map[int64]*accountSnapshot, dispatch *groupedDispatch) (map[int64]compilerAccountFacts, map[int64]*accountSnapshot) {
	var base *StaticView
	if dispatch != nil {
		base = dispatch.base
	}
	facts := make(map[int64]compilerAccountFacts, len(byID))
	var bindings map[int64]*accountSnapshot
	var f compilerAccountFacts // Overwrite the whole value instead of zeroing it per leaf.
	for id, a := range byID {
		if a == nil {
			continue
		}
		if k := a.capacity.key; k.Kind == admission.BindingResource {
			if bindings == nil {
				bindings = make(map[int64]*accountSnapshot)
			}
			bindings[k.ID] = a
			if dispatch != nil {
				a.handoffBinding(k.ID, dispatch.pending, dispatch.published)
			}
		}
		st := a.static.Load()
		if st == nil {
			continue
		}
		// A replaced leaf cannot reuse the old facts, even at the same ID.
		old, _ := base.Account(id)
		sameLeaf := old == a
		if sameLeaf {
			f = base.facts[id]
		}
		if !sameLeaf || f.account != a || f.static != st {
			f = deriveCompilerAccountFacts(a, st)
		}
		facts[id] = f
		if dispatch != nil {
			dispatch.acceptGrouped(id, &f, sameLeaf)
		}
	}
	return facts, bindings
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"go/ast"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/domain"
)

// Re-derive every field from the final leaf, never from the old facts map.
// Compare as values without printing credential-derived fields on failure.
func requireFrozenAccounts(t *testing.T, root *StaticView, ids ...int64) {
	t.Helper()
	require.NotNil(t, root)
	require.Equal(t, len(ids), len(root.byID))
	require.Equal(t, len(ids), len(root.facts))
	bindings := 0
	for _, id := range ids {
		a := root.byID[id]
		require.True(t, a != nil && a.accountID == id)
		st := a.static.Load()
		require.True(t, st != nil && st.acc.ID == id)
		require.True(t, root.facts[id] == deriveCompilerAccountFacts(a, st), "wrong frozen facts for %d", id)
		for _, gid := range st.groupIDs {
			require.True(t, slices.Contains(root.groups[gid].accounts, a), "group %d lost leaf %d", gid, id)
		}
		key := accountResource(id, st.tpl, st.acc.Ext)
		require.True(t, a.capacity.key == key)
		if key.Kind == admission.BindingResource {
			bindings++
			require.True(t, root.bindings[key.ID] == a)
		}
	}
	require.Equal(t, bindings, len(root.bindings))
}

// Count range sites along both actual freeze paths, including helper calls.
// Earlier input, pool and resource passes and later status/latch work are distinct.
func TestReentryFreezeTraversal(t *testing.T) {
	srcs := gateSources(t, gateRoot(t), []string{"internal/scheduler"})
	funcs := make(map[string][]*ast.FuncDecl)
	for _, src := range srcs {
		for _, decl := range src.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				funcs[fn.Name.Name] = append(funcs[fn.Name.Name], fn)
			}
		}
	}
	for entry, after := range map[string]string{"reloadLocked": "CollectRetiredPools", "invalidateGroupsLocked": "mergedLocked"} {
		t.Run(entry, func(t *testing.T) {
			root := funcDeclOf(t, srcs, entry)
			var walks []string
			path := make(map[*ast.FuncDecl]bool)
			var scan func(*ast.FuncDecl)
			scan = func(fn *ast.FuncDecl) {
				if path[fn] {
					return
				}
				path[fn] = true
				defer delete(path, fn)
				types := collectVarTypes(fn)
				active, done := fn != root, false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.CallExpr:
						name := callNameOf(x)
						if fn == root && name == after {
							active = true
							return false
						}
						if fn == root && name == "apply" {
							done = true
						}
						if active && !done {
							for _, callee := range funcs[name] {
								scan(callee)
							}
						}
					case *ast.RangeStmt:
						if !active || done {
							return true
						}
						name, fields, _ := snapChain(x.X)
						if len(fields) != 0 {
							name = fields[len(fields)-1]
						}
						if name == "byID" || name == "facts" || name == "bindings" {
							walks = append(walks, name)
						} else if m, ok := types[name].(*ast.MapType); ok {
							if elem, _, _ := snapChain(m.Value); elem == "accountSnapshot" || elem == "compilerAccountFacts" {
								walks = append(walks, name)
							}
						}
					}
					return true
				})
				if fn == root {
					require.True(t, active && done, "missing freeze boundary")
				}
			}
			scan(root)
			require.Equal(t, []string{"byID"}, walks)
		})
	}
}

func TestReentryFreezeWork(t *testing.T) {
	bound := reentryAccount(41, 3)
	unbound := codexAcc(42, domain.FormatOpenAIResponses, "m", 2, "sibling")
	plain := acc(43, tpl(43, domain.FormatOpenAIChat, nil), 1)
	u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {bound}, 20: {unbound}, 30: {plain}})}
	s := newSchedWithCfg(t, testCfg(), u)
	original := s.View().static
	requireFrozenAccounts(t, original, 41, 42, 43)
	originalFacts := maps.Clone(original.facts)
	first, sibling := takeReentry(t, s, 10, nil), takeReentry(t, s, 20, nil)
	c, other, ordinary := original.byID[41].capacity, original.byID[42].capacity, original.byID[43].capacity
	require.True(t, original.bindings[reentryBinding] == original.byID[41])
	require.True(t, s.accounts.dispatch[42].permit == original.byID[42].permit)

	s.InvalidateGroups([]int64{20, 10})
	unchanged := s.publisher.pending
	requireFrozenAccounts(t, unchanged, 41, 42, 43)
	require.True(t, maps.Equal(original.byID, unchanged.byID))
	requireReceiverChanges(t, s)

	bound = reentryAccount(41, 5)
	u.set(10, []*domain.Account{bound})
	s.InvalidateGroups([]int64{30, 10})
	one := s.publisher.pending
	requireFrozenAccounts(t, one, 41, 42, 43)
	require.True(t, one.byID[41] != original.byID[41] && one.byID[42] == original.byID[42] && one.byID[43] == original.byID[43])
	oneFacts := maps.Clone(one.facts)
	requireReceiverChanges(t, s, receiverUpdate{c, 5})

	// This batch did not load 41. Its pending leaf still needs a receiver.
	s.InvalidateGroups([]int64{20, 30})
	reused := s.publisher.pending
	require.True(t, reused != one && maps.Equal(one.byID, reused.byID))
	requireFrozenAccounts(t, reused, 41, 42, 43)
	requireReceiverChanges(t, s, receiverUpdate{c, 5})
	u.set(40, []*domain.Account{bound})
	s.InvalidateGroups([]int64{20, 40})
	joined := s.publisher.pending
	requireFrozenAccounts(t, joined, 41, 42, 43)
	require.True(t, joined.byID[41] != one.byID[41] && joined.byID[41].permit == original.byID[41].permit)
	require.ElementsMatch(t, []int64{10, 40}, joined.byID[41].static.Load().groupIDs)
	requireReceiverChanges(t, s, receiverUpdate{c, 5})

	bound = reentryAccount(41, 7)
	updated := *unbound
	updated.IdentityRevision++ // no B, but the old dispatch permission must close
	updated.MaxConcurrency = 4
	u.set(10, []*domain.Account{bound})
	u.set(40, []*domain.Account{bound})
	u.set(20, []*domain.Account{&updated})
	u.set(30, []*domain.Account{acc(43, plain.Template, 0)})
	s.InvalidateGroups([]int64{40, 10, 20, 30})
	final := s.publisher.pending
	requireFrozenAccounts(t, final, 41, 42, 43)
	for id, a := range joined.byID {
		require.True(t, final.byID[id] != a && final.byID[id].capacity == a.capacity)
	}
	requireReceiverChanges(t, s, receiverUpdate{c, 7}, receiverUpdate{other, 4}, receiverUpdate{ordinary, 0})
	require.False(t, c.availability.NeedsReceiver(3))
	require.True(t, s.View().static == original && maps.Equal(originalFacts, original.facts) && maps.Equal(oneFacts, one.facts))
	requireFrozenAccounts(t, original, 41, 42, 43)
	requireFrozenAccounts(t, one, 41, 42, 43)
	require.Equal(t, []int64{10}, one.byID[41].static.Load().groupIDs)
	_, allowed := s.AdmitNextRound(first)
	require.True(t, allowed)
	_, allowed = s.AdmitNextRound(sibling)
	require.False(t, allowed)
	s.compileOnce()
	require.True(t, s.View().static == final)
	requireReceiverChanges(t, s)
	require.False(t, c.availability.NeedsReceiver(7) || other.availability.NeedsReceiver(4) || ordinary.availability.NeedsReceiver(0))
	for gid, id := range map[int64]int64{10: 41, 20: 42, 40: 41} {
		pick := takeReentry(t, s, gid, nil)
		require.True(t, pick.Handle.(*selection).lease.acc == final.byID[id])
	}
}

func TestReentryFreezeIsolation(t *testing.T) {
	a := reentryAccount(41, 1)
	u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}})}
	s := newSchedWithCfg(t, testCfg(), u)
	lease := takeReentry(t, s, 10, nil)
	before := s.View()
	s.InvalidateGroup(10)
	pending, gen := s.publisher.pending, s.accounts.gen
	other := reentryAccount(7, 1)
	other.Template, other.TemplateID = a.Template, a.TemplateID
	u.set(10, []*domain.Account{other})
	bad := acc(99, tpl(99, domain.FormatOpenAIChat, nil), 1)
	bad.ProxyID = new(int64(1))
	u.setUngrouped([]*domain.Account{bad})
	require.ErrorIs(t, s.InvalidateAllSync(), ErrEgressNotWired)
	require.True(t, s.View() == before && s.publisher.pending == pending && s.accounts.gen == gen)
	_, ok := s.AdmitNextRound(lease)
	require.True(t, ok)

	u.setUngrouped(nil)
	require.NoError(t, s.InvalidateAllSync())
	next := s.publisher.pending
	requireFrozenAccounts(t, next, 7)
	requireFrozenAccounts(t, pending, 41)
	requireFrozenAccounts(t, before.static, 41)
	old, fresh := before.static.byID[41], next.byID[7]
	require.True(t, s.View() == before && old.capacity == fresh.capacity && old.permit != fresh.permit)
	requireReceiverChanges(t, s) // compare against the installed receiver on B, not the new A's provisional capacity
	_, ok = s.AdmitNextRound(lease)
	require.False(t, ok)
	s.compileOnce()
	_, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
	require.ErrorIs(t, err, RejectBusy)
	lease.Handle.Release()
	require.EqualValues(t, 7, takeReentry(t, s, 10, nil).AccountID)

	for _, mismatch := range []string{"leaf", "static", "missing"} {
		t.Run(mismatch, func(t *testing.T) {
			row := codexAcc(42, domain.FormatOpenAIResponses, "m", 2, "sibling")
			rows := map[int64][]*domain.Account{10: {row}}
			s := newSched(t, newMemLoader(rows))
			// Deliberately inconsistent facts only on an isolated, never published root.
			groups, leaves, err := buildSnapshots(rows, nil, nil, nil)
			require.NoError(t, err)
			base := newStaticView(groups, leaves, s.View().static.identityPools, nil)
			private := leaves[42]
			permit := private.permit
			require.True(t, permit != s.accounts.dispatch[42].permit)
			f := base.facts[42]
			switch mismatch {
			case "leaf":
				f.account = newAccountSnapshot(f.static, &accState{status: domain.StatusActive})
				base.facts[42] = f
			case "static":
				f.static = s.View().static.byID[42].static.Load()
				require.True(t, f.static != private.static.Load())
				base.facts[42] = f
			case "missing":
				delete(base.facts, 42)
			}
			s.publisher.pending = base
			s.InvalidateGroup(10)
			next := s.publisher.pending
			require.True(t, next != base && next.byID[42] == private && private.permit == permit, "a facts miss must not re-accept a reused leaf")
			requireFrozenAccounts(t, next, 42)
		})
	}
}

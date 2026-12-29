// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"encoding/json"
	"go/ast"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/sdkbridge"
)

func TestSIWCReviewWiring(t *testing.T) {
	set := fullWorkerSet()
	delete(set.byName, "siwcEligibility")
	require.Panics(t, func() { assembleWorkers(set, enabledCfg()) }, "missing review worker must fail startup")
	w := &sdkbridge.SIWCEligibilityWorker{}
	set.byName["siwcEligibility"] = w
	plan := assembleWorkers(set, enabledCfg())
	var found int
	for i, entry := range plan {
		if entry.name == "siwcEligibility" {
			found++
			require.Same(t, w, entry.w)
			require.Equal(t, "quotaW", plan[i-1].name)
			require.Greater(t, i, workerSlotIndex("retryWorker"))
		}
	}
	require.Equal(t, 1, found)
	providers := buildOps(plan, nil, nil)
	var exposed int
	for _, p := range providers {
		if p.Name() == "siwc-eligibility" {
			exposed++
			require.Same(t, w, p)
			b, err := json.Marshal(p.Stats())
			require.NoError(t, err)
			require.JSONEq(t, `{"eligibility_admitted":0,"eligibility_suppressed":0,"eligibility_inflight":0,"eligibility_stale":0,"eligibility_confirmed":0,"eligibility_unconfirmed":0}`, string(b))
		}
	}
	require.Equal(t, 1, exposed)

	// These two optional pointer assignments can silently disconnect the
	// registered worker from the proxy, or give it an unfenced read path.
	requireStageField(t, "wiring_codex.go", "proxy.New", 8, "SIWCEligibility", "f.siwcEligibility")
	_, file := wiringParse(t, "wiring_codex.go")
	var deps, handler, review int
	for n := range ast.Preorder(findFuncDecl(t, file, "newCodexFace")) {
		a, ok := n.(*ast.AssignStmt)
		if !ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
			continue
		}
		if lit, ok := a.Rhs[0].(*ast.CompositeLit); ok && isPkgTypeLit(lit, "sdkbridge", "FailureDeps") {
			deps++
			require.Equal(t, "failureDeps", dottedExpr(a.Lhs[0]))
			require.Equal(t, "repos.Accounts", dottedExpr(litValue(lit, "Store")))
			require.Equal(t, "sched", dottedExpr(litValue(lit, "Failer")))
			require.Equal(t, "latchStore", dottedExpr(litValue(lit, "Latch")))
		}
		if call, ok := a.Rhs[0].(*ast.CallExpr); ok {
			switch dottedExpr(call.Fun) {
			case "sdkbridge.NewFailureHandler":
				handler++
				require.Equal(t, "failureDeps", dottedExpr(call.Args[0]))
			case "sdkbridge.NewSIWCEligibilityWorker":
				review++
				require.Equal(t, "f.siwcEligibility", dottedExpr(a.Lhs[0]))
				require.Equal(t, "failureDeps", dottedExpr(call.Args[0]))
				require.Equal(t, "repos.AccountExts.GetOwnedAccountCredential", dottedExpr(call.Args[1]))
				require.Equal(t, "sched.SIWCReviewEgress", dottedExpr(call.Args[2]))
			}
		}
	}
	require.Equal(t, []int{1, 1, 1}, []int{deps, handler, review})
	_, file = wiringParse(t, "wiring_run.go")
	var registered []string
	for n := range ast.Preorder(findFuncDecl(t, file, "buildRuntime")) {
		if kv, ok := n.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.BasicLit); ok && key.Value == `"siwcEligibility"` {
				registered = append(registered, dottedExpr(kv.Value))
			}
		}
	}
	require.Equal(t, []string{"cx.siwcEligibility"}, registered)
}

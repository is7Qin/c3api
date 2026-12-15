// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

// searchNoModelBody 是「请求体没有 model」的 search body（合法 JSON、无 model 键）：
// 选号因此落到默认桶 (openai-search,"")。③④ 用它区分两条不同的 404 机制。
const searchNoModelBody = `{"input":[{"type":"web_search_call","request":{"queries":["q"]}}]}`

// searchFormatGate404Body 是 handleSelectError → writeErr 的 404 信封（尾随换行由
// writeJSON 的 Encoder 带上，故用 JSONEq 而不是字符串相等）。
const searchFormatGate404Body = `{"error":{"message":"no account supports this request format","type":"gateway_error"}}`

// TestSearchRouteGate 是 search 选号越界的**数据面复现**（spec §4 V2，真
// `AIRouter` / 真调度器）：
//
//	① 组含 siwc + search 能力账号，且 siwc 账号 id **最小**（explore 车道按
//	   AccountID 升序，`quality_classify.go:77`）⇒ 基线会先试 siwc；修复后由后者
//	   服务成功、siwc **零尝试**。判别点必须落在观测面上：siwc 的失败是 SDK 本地
//	   reject（`status=0 / not_sent`），**不打上游**，所以「上游被调了几次」在基线与
//	   修复后都一样是 1——只有每次派发的 outcome 能分辨。
//	② 组里只有 siwc ⇒ 404 + 固定信封 + err_logs `status=404/error_type=no_account`。
//	③ 无 blanket 模板的组 + 请求体无 `model` ⇒ 404（缺 `(search,"")` 桶，零上游）。
//	   **回归守卫：基线已绿**（基线的 responses 桶同样没有 `(resp,"")`——模板有
//	   Models）。
//	④ 有 blanket search 模板（`Models/FormatModels/ModelMapping` 全空）的组 + 无
//	   `model` ⇒ 404 且来自 `reservePlanAttempt` 的 `attempt.Validate()`
//	   （`failover_plan.go:67-70`：空 RequestedModel ⇒ 身份非法 ⇒ 释放租约 +
//	   ErrFormatUnavailable），零上游。**回归守卫：基线已绿**。
//
// ③④ 是**两条不同机制**（桶缺席 vs 桶在但身份非法），必须各一条：共享夹具
// `newTestSearchProxy` 的模板有 `Models`，只覆盖 ③。
func TestSearchRouteGate(t *testing.T) {
	t.Run("① siwc + search 能力账号：siwc 零尝试，由后者服务", func(t *testing.T) {
		up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
		defer up.Close()
		store := &captureLogStore{}
		// siwc 账号 id = 10（最小）；模板**只声明 responses**（生产形态：
		// `supported_formats=["openai-responses"]`）。修复后它连 search 候选都不是。
		p, _ := newTestSearchProxy(t, []searchTestAcct{
			{
				id: 10, tplID: 1, credType: credential.TypeSIWC, ext: siwcGuardExt(10, "at-10", "rt-10"),
				formats: []domain.RequestFormat{domain.FormatOpenAIResponses},
			},
			{id: 20, tplID: 2, credType: credential.TypeAPIKey, key: "sk-upstream"},
		}, up.URL, nil, store)
		_, fc := wireObserverHarness(t, p)

		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()
		resp := postSearch(t, srv, searchReqBody, "")
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", string(b))
		require.Equal(t, searchRespRaw, string(b), "由 search 能力账号服务（响应原样）")

		require.Equal(t, 1, upc.callsN(), "恰一次上游接触")
		require.Equal(t, "Bearer sk-upstream", upc.auth(0), "命中 api_key 账号，而不是 siwc")

		// 判别点：siwc 账号**零派发**。基线上它会先被试一次（SDK 本地 reject，
		// 上游计数不变），故这条只有观测面能证。
		flow := fc.snapshot()
		require.Len(t, flow, 1, "恰一次派发（siwc 不在 search 候选里）")
		require.Equal(t, int64(20), flow[0].AccountID, "派发落在 search 能力账号上")
		for _, o := range flow {
			require.NotEqual(t, int64(10), o.AccountID, "siwc 账号不得有任何一次尝试")
		}

		// 收尾一致：usage 行记在 api_key 账号上。
		require.NoError(t, p.rec.Close(context.Background()))
		waitStoreLogs(t, store, 1)
		store.mu.Lock()
		defer store.mu.Unlock()
		require.Equal(t, int64(20), store.logs[0].AccountID)
		require.Equal(t, domain.FormatOpenAISearch, store.logs[0].Format)
	})

	t.Run("② 只有 siwc ⇒ 404 + err_logs no_account", func(t *testing.T) {
		up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
		defer up.Close()
		store := &captureLogStore{}
		p, _ := newTestSearchProxy(t, []searchTestAcct{
			{
				id: 10, tplID: 1, credType: credential.TypeSIWC, ext: siwcGuardExt(10, "at-10", "rt-10"),
				formats: []domain.RequestFormat{domain.FormatOpenAIResponses},
			},
		}, up.URL, nil, store)

		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()
		resp := postSearch(t, srv, searchReqBody, "")
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		require.Equal(t, http.StatusNotFound, resp.StatusCode, "body=%s", string(b))
		require.JSONEq(t, searchFormatGate404Body, string(b), "404 信封固定文案（gateway_error）")
		require.Zero(t, upc.callsN(), "选号失败不触达上游")

		waitStoreLogs(t, store, 1)
		store.mu.Lock()
		defer store.mu.Unlock()
		require.Len(t, store.logs, 1)
		require.Equal(t, http.StatusNotFound, store.logs[0].StatusCode, "err_logs 记 404")
		require.Equal(t, domain.ErrNoAccount, store.logs[0].ErrorType, "error_type=no_account")
	})

	t.Run("③ 无 blanket 模板 + 无 model ⇒ 404（缺默认桶，零上游）", func(t *testing.T) {
		up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
		defer up.Close()
		store := &captureLogStore{}
		// 共享夹具的模板有 Models（白名单账号）⇒ 不建默认桶（回归守卫：基线亦绿）。
		p, _ := newTestSearchProxy(t, []searchTestAcct{
			{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream"},
		}, up.URL, nil, store)

		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()
		resp := postSearch(t, srv, searchNoModelBody, "")
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		require.Equal(t, http.StatusNotFound, resp.StatusCode, "body=%s", string(b))
		require.JSONEq(t, searchFormatGate404Body, string(b))
		require.Zero(t, upc.callsN(), "零上游")

		// 机制：默认桶**缺席** ⇒ 计划阶段就 ErrFormatUnavailable（不是 Validate）。
		_, err := p.sched.NewAttemptPlan(api.AttemptPlanIdentity{RequestID: "probe"},
			scheduler.RouteRefFor(10, string(domain.FormatOpenAISearch), ""))
		require.ErrorIs(t, err, api.ErrFormatUnavailable, "白名单模板 ⇒ 没有 (search,\"\") 桶")
	})

	t.Run("④ 有 blanket search 模板 + 无 model ⇒ 404 来自 attempt.Validate()", func(t *testing.T) {
		up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
		defer up.Close()
		store := &captureLogStore{}
		// blanket：Models / FormatModels / ModelMapping 全空（`models: []string{}` 非 nil
		// 空切片）⇒ ¬HasModelSpace ⇒ 建默认桶 (search,"")。
		p, _ := newTestSearchProxy(t, []searchTestAcct{
			{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream", models: []string{}},
		}, up.URL, nil, store)

		// 机制判别（③ 与 ④ 的分界）：默认桶**存在**，故 404 只可能来自
		// reservePlanAttempt 的 attempt.Validate() 分支。
		_, err := p.sched.NewAttemptPlan(api.AttemptPlanIdentity{RequestID: "probe"},
			scheduler.RouteRefFor(10, string(domain.FormatOpenAISearch), ""))
		require.NoError(t, err, "blanket 模板 ⇒ 默认桶 (search,\"\") 存在")

		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()
		resp := postSearch(t, srv, searchNoModelBody, "")
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		require.Equal(t, http.StatusNotFound, resp.StatusCode, "body=%s", string(b))
		require.JSONEq(t, searchFormatGate404Body, string(b))
		require.Zero(t, upc.callsN(), "零上游")

		// Validate 失败分支必须释放租约（否则并发槽泄漏）。
		ri, ok := p.sched.Runtime(10)
		require.True(t, ok)
		require.Zero(t, ri.Concurrency, "attempt.Validate() 失败分支释放租约")
	})
}

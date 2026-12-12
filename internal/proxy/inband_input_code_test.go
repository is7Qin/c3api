// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- in-band 输入内容类错误码 ⇒ 4xx（spec-inband-input-error-kind A10 / A11） ---
//
// 判据面 = 客户端状态码/文案 + 上游尝试数 + 账号 health 读回 + err_logs 的
// error_type/status_code。上游载荷形状照线上实测（`err_logs` 2026-12-12）：
// `type:"error"` + `error.code`，**不带** status（带 status 的帧归 SDK 的帧→信封层，
// 属 §11 未决-3 的已知偏差）。
//
// 走**真 Proxy 入口**（AIRouter → HandleResponses）+ httptest 假上游，不 mock relay。

// inbandCtxLenMsg 上游 context window 文案（线上原文；客户端 body 与 err_logs 共用断言面）。
const inbandCtxLenMsg = "Your input exceeds the context window of this model. Please adjust your input and try again."

// inbandCtxLenFrame 输入内容类拒绝帧：`error.code=context_length_exceeded`，无 status。
const inbandCtxLenFrame = `data: {"type":"error","error":{"code":"context_length_exceeded","message":"` + inbandCtxLenMsg + `"}}` + "\n\n"

// inbandNoCodeFrame 同形但**无 code**（A11 的对照面：仍走 5xx 归因 + 换号）。
const inbandNoCodeFrame = `data: {"error":{"type":"server_error","message":"` + inbandServerErrMsg + `"}}` + "\n\n"

// codexScriptUpstream 按脚本回放的 codex HTTP 直连假上游（`/backend-api/codex/responses`），
// 记录尝试次数与每次的 Authorization（failover 断言面）。脚本按**尝试序号**取；
// 越界时复用最后一段（A11 需要每一跳都回同一帧）。
type codexScriptUpstream struct {
	mu    sync.Mutex
	hits  int
	auths []string
}

func (u *codexScriptUpstream) attempts() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func (u *codexScriptUpstream) authSet() map[string]bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make(map[string]bool, len(u.auths))
	for _, a := range u.auths {
		out[a] = true
	}
	return out
}

func newCodexScriptUpstream(t *testing.T, scripts ...string) (*httptest.Server, *codexScriptUpstream) {
	t.Helper()
	require.NotEmpty(t, scripts, "至少一段脚本")
	u := &codexScriptUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		u.mu.Lock()
		u.hits++
		idx := u.hits - 1
		u.auths = append(u.auths, r.Header.Get("Authorization"))
		u.mu.Unlock()
		if idx >= len(scripts) {
			idx = len(scripts) - 1
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		if _, err := io.WriteString(w, scripts[idx]); err != nil {
			return
		}
		fl.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, u
}

// inbandErrRow 取唯一一条 err_logs 行（错误明细成员资格）。
func inbandErrRow(t *testing.T, rows []*domain.UsageLog) *domain.UsageLog {
	t.Helper()
	var out []*domain.UsageLog
	for _, l := range rows {
		if l.ErrorType != domain.ErrNone {
			out = append(out, l)
		}
	}
	require.Len(t, out, 1, "恰一条 err_logs 行；rows=%+v", rows)
	return out[0]
}

// TestInbandInputCodeNoFailover 上游在流内声明输入内容类拒绝（首帧即错，未提交）：
//
//	A10：已知码 ⇒ 归类 `4xx|400`、**只尝试 1 次**（不换号）、账号不冷却、客户端 400
//	     且 body 含上游 message（body 沿用出口现状 = PayloadError.RawJSON，不含 code）；
//	A11：无 code ⇒ 仍 5xx 归因 + 状态 0 + 仍换号（BASE 行为回归）。
func TestInbandInputCodeNoFailover(t *testing.T) {
	t.Run("已知码 context_length_exceeded ⇒ 4xx|400 且不换号不冷却", func(t *testing.T) {
		testHealthSink.reset()
		hr := newHealthReadback(t)
		up, u := newCodexScriptUpstream(t, inbandCtxLenFrame)
		store := &captureLogStore{}
		// 两个候选：BASE（状态 0 ⇒ network）会换号，本用例钉住"不换号"。
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
			map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10"), 20: codexPATExt(20, "pat-20")},
			up.URL, nil, nil, store)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":true}`)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)

		require.Equal(t, http.StatusBadRequest, resp.StatusCode,
			"输入内容类拒绝 ⇒ 客户端 400（BASE 是 502）；body=%q", body)
		require.Contains(t, string(body), inbandCtxLenMsg,
			"body 沿用出口现状（codex 车道透传 PayloadError.RawJSON，含上游 message）；body=%q", body)
		require.NotContains(t, string(body), "context_length_exceeded",
			"Code 不进客户端错误体（§6）；body=%q", body)
		require.Equal(t, 1, u.attempts(), "已知码 ⇒ 不换号：上游恰一次尝试")

		require.NoError(t, p.rec.Close(context.Background()))
		waitStoreLogs(t, store, 1)
		rows := storeRows(store)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
			"未提交失败：usage_logs 0 行、err_logs 恰 1 行；rows=%+v", rows)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.Err4xx, row.ErrorType, "归类 4xx")
		require.Equal(t, http.StatusBadRequest, row.StatusCode, "归类 400")
		require.NotNil(t, row.ErrorMessage)
		require.Contains(t, *row.ErrorMessage, inbandCtxLenMsg, "err_logs 必须含上游 message")

		// 账号不冷却：seed-4xx-400 的 Then 为空 ⇒ 无规则动作、无 health 记录。
		p.sched.FlushRules()
		require.Empty(t, testHealthSink.eventsFor(1), "4xx 全透：不得产生规则动作事件")
		require.Empty(t, testHealthSink.eventsFor(2), "另一账号零尝试")
		require.Empty(t, hr.statesFor(t, 1), "不得写 health 记录、不得进入冷却")
		require.Empty(t, hr.statesFor(t, 2), "不得写 health 记录、不得进入冷却")
	})

	// A11 回归：无 code 的载荷仍按 BASE 处理（5xx 归因 + 状态 0 ⇒ 换号）。
	t.Run("无 code 的载荷 ⇒ 仍 5xx 归因且仍换号", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newCodexScriptUpstream(t, inbandNoCodeFrame) // 两跳都回同一帧
		store := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
			map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10"), 20: codexPATExt(20, "pat-20")},
			up.URL, nil, nil, store)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":true}`)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)

		// 归类面：无码 ⇒ 5xx + 状态 0（A8 单测的端到端对照钉，口径与 BASE 逐字一致）。
		f := classifyStreamFailure(&sserelay.PayloadError{Type: "server_error", Message: inbandServerErrMsg})
		require.Equal(t, domain.Err5xx, f.ET, "无码/未知码 ⇒ 维持 5xx（未知即上游坏了）")
		require.Equal(t, rule.Kind5xx, f.Kind)
		require.Zero(t, f.Status, "上游没声明码 ⇒ 不合成状态")

		// 换号面：状态 0 ⇒ 仍按连接级重试，两个账号各打一次（顺序由候选快照决定，
		// 这里只钉"落到了不同账号"）。
		require.Equal(t, 2, u.attempts(), "无 code ⇒ 仍换号（BASE 行为）")
		auths := u.authSet()
		require.Len(t, auths, 2, "两次尝试必须落在不同账号；auths=%v", auths)
		require.True(t, auths["Bearer pat-10"] && auths["Bearer pat-20"], "auths=%v", auths)
		require.Equal(t, http.StatusBadGateway, resp.StatusCode,
			"耗尽面状态/文案与 BASE 逐字一致；body=%q", body)
		require.Equal(t, "Upstream request failed", gjsonString(body, "error.message"))

		require.NoError(t, p.rec.Close(context.Background()))
		waitStoreLogs(t, store, 1)
		rows := storeRows(store)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows), "rows=%+v", rows)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.ErrNetwork, row.ErrorType, "零状态未提交失败仍按连接级记账")
		require.Zero(t, row.StatusCode)
	})
}

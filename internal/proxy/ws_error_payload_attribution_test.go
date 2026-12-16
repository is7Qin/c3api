// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
)

// --- 入站 WS：错误载荷优先 + 已完成轮门（spec upstream-error-attribution 切片 A
// §2 A2/A3、§9 V6–V8） ---
//
// 归因顺序（A2）：`end` 为 upstream closed/error 且本轮**未**终态时，流内错误载荷
// 优先于关闭码——载荷是上游对失败原因的明确表态（429/4xx/5xx 按既有码表）。用户
// 可见变化只有一条：错误分支的客户端关闭码由 BASE 的「传播上游关闭码（1011）」
// 变成 **1000**（`relayWSPropagate` 的 `*sserelay.PayloadError` 分支，上游确实
// 是正常/带内声明，不虚构 1011）。
//
// 已完成轮门（A3）：本轮已到终态（completed/incomplete）之后的错误帧是**轮外**
// 陈旧载荷，不得覆盖归因、不得冷却账号；`upPayloadErr` 的清零判据也从
// `== respFrameCompleted` 扩到 `kind.usageTerminal()`（completed|incomplete），
// 否则 incomplete 轮的陈旧载荷会泄漏进下一轮。

// wsQuotaPayloadFrame 入站 WS 车道上的配额耗尽帧（无 status，与 codex 直连车道同
// 形状——判据是 `sserelay.AsPayloadError`，两车道共用同一帧分类器）。
const wsQuotaPayloadFrame = codexWSQuotaNoStatusFrame

// wsRoundIncompleteFrame 一轮的**合法截断终态**（max_output_tokens /
// content_filter）：usage 口径的终态之一（`respFrameKind.usageTerminal()`）。
const wsRoundIncompleteFrame = `{"type":"response.incomplete","response":{"id":"rsp_inc_1"}}`

// wsRoundCreatedFrame 下一轮起点（只有 `response.created` 能翻轮，§6.1）。
const wsRoundCreatedFrame = `{"type":"response.created","response":{"id":"rsp_inc_2"}}`

// TestWSErrorPayloadAttributionQuotaWithUpstreamErrorClose（V6）：上游先发配额
// 错误帧、再以 1011 异常关闭 ⇒ **载荷优先**：客户端 429 语义 + `StateRetryAfter`
// 且冷却 ≥10m + err_logs 上游原文 + 客户端关闭码 1000。
//
// BASE 对照（鉴别力）：BASE 只在 `end == relayEndUpstreamClosed` 时改判，1011
// 落在 `relayEndUpstreamError` ⇒ 载荷被丢弃 ⇒ 归因 **network + 5s**
// （seed-network，StateOPEN）且客户端收 1011。所以本用例断言的是 A2 的可见差别，
// 不是「既有行为也在」的假绿。
func TestWSErrorPayloadAttributionQuotaWithUpstreamErrorClose(t *testing.T) {
	testHealthSink.reset()
	hr := newHealthReadback(t)
	up, _ := fakeResponsesWSAbnormalClose(t, wsQuotaPayloadFrame)
	logs := &captureLogStore{}
	p, srv := wsHealthProxy(t, up.URL, logs)

	c := wsDialInbound(t, srv)
	defer c.CloseNow()
	got := wsReadFrames(t, c, 1)
	require.Contains(t, got[0], `"type":"error"`, "错误帧照旧 1:1 转发客户端（观感不变）")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	rows := drainLogs(t, p, logs)
	row := failureRow(t, rows)
	require.Equal(t, domain.Err429, row.ErrorType,
		"载荷优先 ⇒ 429（BASE 会把它丢成 network）")
	require.Equal(t, 429, row.StatusCode, "码表换算出的状态进落库面")
	require.NotNil(t, row.ErrorMessage)
	require.Contains(t, *row.ErrorMessage, inbandQuotaMsg, "err_logs 必须含上游原文")

	p.sched.FlushRules()
	events := testHealthSink.eventsFor(1)
	require.Len(t, events, 1, "失败账号恰一条规则事件；events=%+v", events)
	require.Equal(t, rule.Kind429, events[0].kind, "健康 kind 必须来自载荷（429），不是关闭码（network）")
	require.Equal(t, 10*time.Minute, events[0].floor, "耗尽族 10m 相对冷却下限必须随事件走")

	states := hr.statesFor(t, 1)
	require.Len(t, states, 1, "失败账号必须有一条 health 记录")
	for _, st := range states {
		require.Equal(t, scheduler.StateRetryAfter, st, "seed-429 ⇒ RetryAfter（BASE 的 seed-network 是 OPEN）")
	}
	var until time.Duration
	for key, e := range hr.h.View() {
		if key.AccountID != 1 {
			continue
		}
		if d := time.UnixMilli(e.ExpiresAt).Sub(time.Now()); d > until {
			until = d
		}
	}
	require.GreaterOrEqualf(t, until, 10*time.Minute-5*time.Second,
		"耗尽族下限必须生效（实际 %s）", until)
	require.Lessf(t, until, 15*time.Minute, "下限是 10m 常量而不是被别的档位放大（实际 %s）", until)
}

// TestWSErrorPayloadAttributionCompletedRoundGate（V7）：已完成轮门三臂。
//   - ① completed 之后错误帧 + 1011 ⇒ 陈旧载荷不覆盖归因（仍走 upstream-closed
//     分支：上游关闭握手 1000、不 CloseNow）、不冷却；
//   - ② incomplete 之后错误帧 + 1011 ⇒ 同口径（incomplete 与 completed 同权）；
//   - ③ incomplete（清零载荷）→ created 翻轮 → 1011 无错误帧 ⇒ 失败行 **network**
//     （不是 429）、健康 `KindNetwork`（无 Kind429）、`StateOPEN`（不是 RetryAfter）
//     —— 钉住 `usageTerminal` 清零；无清零时陈旧载荷会把 ③ 归成 429。
//
// ①② 用 `fakeTransport` 单测面：**唯一能观测「归因未被覆盖」的出口**是上游关闭
// 传播（closed 分支 `up.Close(1000)` vs error 分支 `up.CloseNow()`）——客户端关闭码
// 在两支都是 1000（PayloadError 分支），失败行则因本轮已终态而根本不写，故真 Proxy
// 面看不见差别。
func TestWSErrorPayloadAttributionCompletedRoundGate(t *testing.T) {
	first := []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)

	// 结束状态断言（①② 共用）：无冷却、无失败行、上游走关闭握手。
	assertStalePayloadNotAttributed := func(t *testing.T, env *relayWSTestEnv) {
		t.Helper()
		require.Equal(t, websocket.StatusNormalClosure, env.ft.closeCodeN(),
			"本轮已终态 ⇒ 走 relayEndUpstreamClosed 分支（up.Close(1000)），陈旧载荷不改判")
		require.False(t, env.ft.closeNow.Load(), "不得走错误分支的 CloseNow 直拆")
		require.NoError(t, env.p.rec.Close(context.Background()))
		require.NoError(t, env.p.errlog.Close(context.Background()))
		env.store.mu.Lock()
		rows := append([]*domain.UsageLog(nil), env.store.logs...)
		env.store.mu.Unlock()
		require.Equal(t, logTracks{usage: 1, errs: 0, abort: 0}, inbandTracks(rows),
			"已完成轮只留一条成功行（陈旧载荷不改归因、不追加失败行）；rows=%+v", rows)
		require.Equal(t, domain.ErrNone, rows[0].ErrorType)
		env.p.sched.FlushRules()
		require.Empty(t, testHealthSink.eventsFor(1), "已完成轮之后的错误帧不得冷却账号")
	}

	t.Run("① completed 后错误帧 + 1011 ⇒ 不覆盖归因、不冷却", func(t *testing.T) {
		testHealthSink.reset()
		ft := &fakeTransport{readQueue: []fakeRead{
			{typ: websocket.MessageText, frame: []byte(responsesWSCompletedFrame)},
			{typ: websocket.MessageText, frame: []byte(wsQuotaPayloadFrame)},
			{err: websocket.CloseError{Code: websocket.StatusInternalError}},
		}}
		env, c, _ := newRelayWSTest(t, ft, nil, first)
		require.Equal(t, responsesWSCompletedFrame, string(readResponsesWSFrame(t, c)), "completed 帧原样透传")
		require.Equal(t, wsQuotaPayloadFrame, string(readResponsesWSFrame(t, c)), "错误帧照旧 1:1 转发")
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		r := <-env.out
		require.True(t, r.handled)
		assertStalePayloadNotAttributed(t, env)
	})

	t.Run("② incomplete 后错误帧 + 1011 ⇒ 同口径（incomplete 与 completed 同权）", func(t *testing.T) {
		testHealthSink.reset()
		ft := &fakeTransport{readQueue: []fakeRead{
			{typ: websocket.MessageText, frame: []byte(wsRoundIncompleteFrame)},
			{typ: websocket.MessageText, frame: []byte(wsQuotaPayloadFrame)},
			{err: websocket.CloseError{Code: websocket.StatusInternalError}},
		}}
		env, c, _ := newRelayWSTest(t, ft, nil, first)
		require.Equal(t, wsRoundIncompleteFrame, string(readResponsesWSFrame(t, c)), "incomplete 帧原样透传")
		require.Equal(t, wsQuotaPayloadFrame, string(readResponsesWSFrame(t, c)), "错误帧照旧 1:1 转发")
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		r := <-env.out
		require.True(t, r.handled)
		assertStalePayloadNotAttributed(t, env)
	})

	t.Run("③ incomplete → created 翻轮 → 1011 无错误帧 ⇒ network/OPEN（清零钉住）", func(t *testing.T) {
		testHealthSink.reset()
		hr := newHealthReadback(t)
		up, _ := fakeResponsesWSAbnormalClose(t, wsQuotaPayloadFrame, wsRoundIncompleteFrame, wsRoundCreatedFrame)
		logs := &captureLogStore{}
		p, srv := wsHealthProxy(t, up.URL, logs)

		c := wsDialInbound(t, srv)
		defer c.CloseNow()
		got := wsReadFrames(t, c, 3)
		require.Contains(t, got[0], `"type":"error"`)
		require.Equal(t, wsRoundIncompleteFrame, got[1])
		require.Equal(t, wsRoundCreatedFrame, got[2], "created 帧照旧透传并翻轮")
		readResponsesWSClose(t, c, websocket.StatusInternalError)

		rows := drainLogs(t, p, logs)
		// 第 1 轮成功行（usage_logs）+ 第 2 轮失败行（已交付的失败双轨：本轮
		// `response.created` 已写出 ⇒ businessN>0 ⇒ sent_ambiguous 可计费，两表各一行）。
		require.Equal(t, logTracks{usage: 2, errs: 1, abort: 0}, inbandTracks(rows),
			"第 1 轮成功行 + 第 2 轮失败行；rows=%+v", rows)
		row := failureRow(t, rows)
		require.Equal(t, domain.ErrNetwork, row.ErrorType,
			"incomplete 已清零陈旧载荷 ⇒ 第 2 轮的无载荷 1011 归 network（无清零时会被归成 429）")
		require.Equal(t, 0, row.StatusCode, "关闭帧无上游状态 ⇒ 0")

		p.sched.FlushRules()
		events := testHealthSink.eventsFor(1)
		require.Len(t, events, 1, "失败账号恰一条规则事件；events=%+v", events)
		require.Equal(t, rule.KindNetwork, events[0].kind,
			"健康 kind 必须来自关闭帧（network）而不是陈旧载荷（429）")
		require.Zero(t, events[0].floor, "network 不带耗尽族下限")
		states := hr.statesFor(t, 1)
		require.Len(t, states, 1)
		for _, st := range states {
			require.Equal(t, scheduler.StateOPEN, st,
				"seed-network ⇒ OPEN 5s（陈旧载荷会把它变成 seed-429 的 RetryAfter）")
		}
	})
}

// TestWSErrorPayloadAttributionNoPayload1011Truncation（V8）：无载荷的 1011 截断回归
// ——归因仍是 network、状态 0、文案仍是关闭帧描述（不含任何载荷文案）；既有
// `TestRelayWSUpstreamError` 同时守分类路径③。
func TestWSErrorPayloadAttributionNoPayload1011Truncation(t *testing.T) {
	testHealthSink.reset()
	ft := &fakeTransport{readQueue: []fakeRead{
		{typ: websocket.MessageText, frame: []byte(responsesWSCompletedFrame)},
		{typ: websocket.MessageText, frame: []byte(roundWireCreated("rsp_2"))},
		{err: websocket.CloseError{Code: websocket.StatusInternalError}},
	}}
	env, c, _ := newRelayWSTest(t, ft, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
	require.Equal(t, responsesWSCompletedFrame, string(readResponsesWSFrame(t, c)), "completed 帧原样透传")
	require.Equal(t, string(roundWireCreated("rsp_2")), string(readResponsesWSFrame(t, c)), "下一轮首帧原样透传")
	readResponsesWSClose(t, c, websocket.StatusInternalError) // 上游 1011 → 客户端 1011
	r := <-env.out
	require.True(t, r.handled)
	require.True(t, ft.closeNow.Load(), "上游错误 ⇒ CloseNow 直拆（免握手等待）")

	require.NoError(t, env.p.rec.Close(context.Background()))
	require.NoError(t, env.p.errlog.Close(context.Background()))
	env.store.mu.Lock()
	rows := append([]*domain.UsageLog(nil), env.store.logs...)
	env.store.mu.Unlock()
	// 第 1 轮成功行 + 第 2 轮失败行（`response.created` 已写出 ⇒ sent_ambiguous
	// 可计费，两表各一行——与 `TestRelayWSUpstreamError` 的同款行账）。
	require.Equal(t, logTracks{usage: 2, errs: 1, abort: 0}, inbandTracks(rows), "rows=%+v", rows)
	row := failureRow(t, rows)
	require.Equal(t, domain.ErrNetwork, row.ErrorType, "无载荷 1011 ⇒ network（序 5），文案与分类都不变")
	require.Equal(t, 0, row.StatusCode)
	require.NotNil(t, row.ErrorMessage)
	require.Contains(t, *row.ErrorMessage, "status = StatusInternalError",
		"文案仍是关闭帧描述（没有载荷可拼）；got=%q", *row.ErrorMessage)
}

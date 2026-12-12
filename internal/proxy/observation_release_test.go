// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/quality"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
)

// 观测面「拒收也消费 pin」的验收（spec `dispatch-observation-release` A1–A3）。
//
// 三件事必须同时成立，缺一条这个切片就是假的：
//  1. **pin 恰好消费一次**：`quality.Recorder.GlobalInflight()` 归零（且不为负），
//     请求结束/观察器收尾之后 `CloseWithContext` 不再被钉死；
//  2. **拒收不是观测**：flow 零行、quality attempts 零、health sink 零次、release
//     回调零次（lease 归 loop/caller，observerFor 注释已声明）；
//  3. **拒收不静默**：`observation_rejected` 恰 +1（唯一计数点，D2 之后两条腿共用）。
//
// 判别力锚在 `GlobalInflight` 与 health sink 上：`Begin` 在单点泄漏时不判别
// （`EffectiveMaxInflight` 是 64，一次泄漏照样能 Begin），不能当主断言。

// newReleaseObserverFixture 起一个真实 quality.Recorder 并借出一个 AttemptContext：
// 返回的 recorder 用于读 `GlobalInflight`（pin 计数的可观测事实），ctx 是被钉住的
// 那一位。cleanup 里 Close 前断言 inflight 已归零——泄漏的用例不该静默通过。
func newReleaseObserverFixture(t *testing.T) (*quality.Recorder, *quality.AttemptContext) {
	t.Helper()
	rec, err := quality.NewRecorder(64)
	require.NoError(t, err)
	ctx := rec.Begin(quality.CanonicalKey([32]byte{1}, [32]byte{2}, [32]byte{3}))
	require.False(t, ctx.IsZero(), "前提：fixture 必须真的持有一个 pin")
	require.EqualValues(t, 1, rec.GlobalInflight(), "前提：pin 已借出")
	t.Cleanup(func() {
		if t.Failed() {
			// 失败现场保留 inflight 原值，便于读诊断；Close 用短预算避免挂死。
			cctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_ = rec.CloseWithContext(cctx)
			return
		}
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, rec.CloseWithContext(cctx), "用例收尾时 pin 必须已归零（否则停机排空被钉死）")
	})
	return rec, ctx
}

// illegalZeroFrameOutcome 是「零业务帧 + sent_ambiguous」的非法 outcome（H7 现场
// 的同型事实）：Validate 在提交态一致性检查就拒收（`sent_ambiguous requires
// BusinessFrameSent`），而 `IsCountedForQuality()` 仍为真——这正是 BASE 上
// 「非法 outcome 照样 MarkResult、冷却账号」的入口。
func illegalZeroFrameOutcome() AttemptOutcome {
	o := validBase()
	o.Result = ResultFailed
	o.HTTPStatus = 0
	o.Commit = CommitSentAmbiguous
	o.BusinessFrameSent = false
	o.Terminal = true
	return o
}

// requireRejectionIsNotAnObservation 断言一次拒收没有留下任何观测面事实。
func requireRejectionIsNotAnObservation(t *testing.T, flow *flowCapture, rec *quality.Recorder, healthCalls *atomic.Int32) {
	t.Helper()
	require.Empty(t, flow.snapshot(), "拒收不产 flow 事实（已知限制，本切片不动）")
	require.Zero(t, snapshotQualityAttempts(rec), "拒收不进 quality 观测")
	require.Zero(t, healthCalls.Load(), "非法 outcome 永不触发 MarkResult（health sink 0 次）")
	require.Zero(t, rec.GlobalInflight(), "拒收也必须消费 pin：GlobalInflight 归零且不为负")
}

// --- A1：观察器层四类拒绝各自消费 pin ---

// TestAttemptObserverRejectionConsumesThePin 表驱动覆盖 `Complete` 的三条拒绝分支
// 与 `Cancel` 的非取消分支：每条都返回原错误、消费 pin 恰一次、不调 release、
// 二次终态 no-op。D1 之前这四条全部 pin 悬空（`GlobalInflight` 永不归零）。
func TestAttemptObserverRejectionConsumesThePin(t *testing.T) {
	cases := []struct {
		name    string
		reject  func(t *testing.T, o *AttemptObserver) error
		wantErr func(t *testing.T, err error)
	}{
		{
			name: "validate failure",
			reject: func(t *testing.T, o *AttemptObserver) error {
				return o.Complete(illegalZeroFrameOutcome(), nil)
			},
			wantErr: func(t *testing.T, err error) {
				require.ErrorContains(t, err, "sent_ambiguous requires BusinessFrameSent")
			},
		},
		{
			name: "not dispatched",
			reject: func(t *testing.T, o *AttemptObserver) error {
				// Validate 合法（非派发 outcome 无派发元数据、not_sent/status 0），
				// 但 IsDispatched=false ⇒ 走第二条拒绝分支。
				nonDispatched := AttemptOutcome{
					ID: "a1", Commit: CommitNotSent, Result: ResultLocalReject,
				}
				require.NoError(t, nonDispatched.Validate(), "前提：该 outcome 必须只有「非派发」这一个毛病")
				return o.Complete(nonDispatched, nil)
			},
			wantErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrAttemptObserverNotDispatched)
			},
		},
		{
			name: "invalid health kind",
			reject: func(t *testing.T, o *AttemptObserver) error {
				return o.Complete(validBase(), &AttemptHealthEvent{Kind: rule.Kind(99)})
			},
			wantErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrAttemptObserverHealthKind)
			},
		},
		{
			name: "cancel without cancel result",
			reject: func(t *testing.T, o *AttemptObserver) error {
				require.NoError(t, validBase().Validate(), "前提：合法成功 outcome 只是「不是取消」")
				return o.Cancel(validBase())
			},
			wantErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrAttemptObserverNotDispatched)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, qctx := newReleaseObserverFixture(t)
			var healthCalls, flowCalls, releaseCalls atomic.Int32
			observer := NewAttemptObserver(qctx,
				func(AttemptOutcome, AttemptHealthEvent) { healthCalls.Add(1) },
				func(AttemptOutcome) { flowCalls.Add(1) },
				func() { releaseCalls.Add(1) },
			)

			err := tc.reject(t, observer)
			tc.wantErr(t, err)
			// pin 已消费：CAS 置位 + inflight 归零；release 归 loop/caller ⇒ 仍为 0。
			require.True(t, qctx.IsCompleted(), "拒绝分支必须消费 pin（IsCompleted 为真）")
			require.EqualValues(t, 0, rec.GlobalInflight(), "pin 恰好归还一次")
			require.Equal(t, int32(0), releaseCalls.Load(), "拒绝分支不调 releaseOnce（lease 归 loop/caller）")
			require.Equal(t, int32(0), flowCalls.Load(), "拒绝不产 flow 观测")
			require.Equal(t, int32(0), healthCalls.Load(), "拒绝不投递健康事实")

			// 幂等：拒绝后再次合法终态 / Abandon 都是 no-op，pin 不会被消费两次
			// （双消费会把 admission 减成负数 ⇒ GlobalInflight 变成巨大的非零值）。
			require.NoError(t, observer.Complete(validBase(), &AttemptHealthEvent{Kind: rule.KindOK}))
			observer.Abandon()
			require.EqualValues(t, 0, rec.GlobalInflight(), "二次终态不得二次消费 pin（不得为负）")
			require.Equal(t, int32(0), releaseCalls.Load(), "no-op 终态同样不 release")
			require.Equal(t, int32(0), flowCalls.Load(), "no-op 终态不产 flow")
			require.Equal(t, int32(0), healthCalls.Load(), "no-op 终态不投递健康事实")
			require.Zero(t, snapshotQualityAttempts(rec), "rejected attempt 不是一次 quality 观测")
		})
	}
}

// TestAttemptObserverAbandonSharesTheSingleTail Abandon 与拒绝分支共用同一条收尾
// 实现（D1 要求「不并存两套」）：Abandon 之后再次 Abandon/Complete 也是 no-op，
// 且 release 依旧为 0。
func TestAttemptObserverAbandonSharesTheSingleTail(t *testing.T) {
	rec, qctx := newReleaseObserverFixture(t)
	var releaseCalls atomic.Int32
	observer := NewAttemptObserver(qctx, nil, nil, func() { releaseCalls.Add(1) })
	observer.Abandon()
	require.True(t, qctx.IsCompleted())
	require.EqualValues(t, 0, rec.GlobalInflight())
	observer.Abandon()
	require.NoError(t, observer.Complete(validBase(), nil))
	require.EqualValues(t, 0, rec.GlobalInflight(), "Abandon 的 CAS 与拒绝路径同源：不会二次消费")
	require.Equal(t, int32(0), releaseCalls.Load())
}

// --- A2：出口层四条腿 ---

// TestObservationRejectionReleasesQualityPin 覆盖 handled=true 收敛点与
// handled=false 分类缝的三条腿，每条都断言「拒收 = 无观测 + 计数 +1 + pin 归零」：
//
//	(a) `observeDispatchFailure` 喂非法 code（304）：handled=false 分类缝，今天**可达**
//	    （streamUpstreamStatus 只归一 2xx-非-200，3xx 原样透传）。BASE 上这条路是唯一
//	    真泄漏车道：拒绝后 pipeline 把 openDispatch 置空，deferred abandon 成 no-op。
//	(b) `d != nil` 经 `Complete` 拒绝（handled=true 收敛点）。
//	(c) `d == nil` 经 `Validate` 拒绝（直接调 caller、不经 loop 的形态）。
//
// health sink 用两条腿判别：(b) 的 health 非 nil 且 Kind5xx（seed-5xx 有 throttle 动作
// ⇒ BASE 上必然投递一次）；(c) 同形，且 BASE 上连拒收计数都不会 +1（d == nil 分支当时
// 整块跳过）。
func TestObservationRejectionReleasesQualityPin(t *testing.T) {
	t.Run("classification seam rejects illegal upstream status", func(t *testing.T) {
		up := fakeOpenAI(t, "")
		defer up.Close()
		p := newTestProxy(t, up.URL, 1)
		rec, flow := wireObserverHarness(t, p)
		var healthCalls atomic.Int32
		sel, _, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
			scheduler.AttemptPlanIdentity{RequestID: "req-304", UserID: 1})
		require.NoError(t, err)
		callCtx, dispatch := p.beginDispatch(context.Background(), sel, attempt, nil)
		require.NotNil(t, dispatch)
		require.EqualValues(t, 1, rec.GlobalInflight(), "派发时 pin 已借出")
		p.observeDispatchFailure(callCtx, dispatch, http.StatusNotModified)
		require.Equal(t, int64(1), rejectedOf(NewDispatchObserverStats(p)),
			"分类缝的 Complete 拒收恰计数一次（上游 304 可达）")
		requireRejectionIsNotAnObservation(t, flow, rec, &healthCalls)
		// pipeline 在这里会把 openDispatch 置空 ⇒ deferred abandon 成 no-op：
		// BASE 上这一位永远借走（GlobalInflight=1）。
		dispatch.abandon()
		require.EqualValues(t, 0, rec.GlobalInflight(), "收尾后再 abandon 仍是 no-op（不得为负）")
	})

	t.Run("owner complete rejection", func(t *testing.T) {
		testHealthSink.reset()
		up := fakeOpenAI(t, "")
		defer up.Close()
		p := newTestProxy(t, up.URL, 1)
		rec, flow := wireObserverHarness(t, p)
		var healthCalls atomic.Int32
		sel, _, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
			scheduler.AttemptPlanIdentity{RequestID: "req-owner", UserID: 1})
		require.NoError(t, err)
		callCtx, dispatch := p.beginDispatch(context.Background(), sel, attempt, nil)
		require.NotNil(t, dispatch)
		require.EqualValues(t, 1, rec.GlobalInflight())

		p.observeDispatchOutcome(callCtx, illegalZeroFrameOutcome(), &AttemptHealthEvent{Kind: rule.Kind5xx, ErrorMessage: "zero frame"})
		require.Equal(t, int64(1), rejectedOf(NewDispatchObserverStats(p)), "拒收恰计数一次")
		p.sched.FlushRules()
		require.Empty(t, testHealthSink.throttles(), "非法 outcome 永不 MarkResult（health sink 0 次）")
		requireRejectionIsNotAnObservation(t, flow, rec, &healthCalls)
	})

	t.Run("no owner observation validates before marking", func(t *testing.T) {
		testHealthSink.reset()
		up := fakeOpenAI(t, "")
		defer up.Close()
		p := newTestProxy(t, up.URL, 1)
		var healthCalls atomic.Int32
		// d == nil 形态：直接调 caller、不经 loop（无 owner 观测）。
		p.observeDispatchOutcome(context.Background(), illegalZeroFrameOutcome(), &AttemptHealthEvent{Kind: rule.Kind5xx, ErrorMessage: "zero frame"})
		require.Equal(t, int64(1), rejectedOf(NewDispatchObserverStats(p)),
			"无 owner 观测时由 Validate 拒收并计数（BASE 这里整块跳过：既不计数也照样 MarkResult）")
		p.sched.FlushRules()
		require.Empty(t, testHealthSink.throttles(), "非法 outcome 永不 MarkResult（health sink 0 次）")
		require.Zero(t, healthCalls.Load())
	})
}

// anthropicIllegalUsageUpstream 是真实的 anthropic 非流式上游：200 + 正常消息体，
// 但 `usage.input_tokens` 为负。这条体面走到 `caller_anthropic.go` 的非流式成功
// 出口（health = KindOK、**零前置校验**），构造出的 outcome 在 `AttemptUsage`
// 检查处非法 —— 即 spec A2(d) 要求的「真不前置校验的真实车道」。
func anthropicIllegalUsageUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/messages", r.URL.Path)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "m1", "type": "message", "model": body["model"],
			"usage": map[string]any{"input_tokens": -1, "output_tokens": 6},
		})
	}))
}

// TestObservationRejectionSkipsHealthMarking 是 A2 的 (d) 腿：**真实车道**（anthropic
// 非流式成功出口 `caller_anthropic.go` 的 `p.observeDispatchOutcome(ctx, out, health)`，
// `.Validate()` 计数 0、health 非 nil）+ 非法 outcome（负 token 用量）。
//
// 断言：`observation_rejected` 恰 +1、flow 零行、`GlobalInflight()==0`、health sink 0 次。
// **BASE 红证据**：同一条用例在 BASE 上是 health sink ≥1（`MarkResult` 在拒收之后照样
// 执行 ⇒ 非法 outcome 被当成健康事实冷却账号）——见实现报告。
func TestObservationRejectionSkipsHealthMarking(t *testing.T) {
	testHealthSink.reset()
	up := anthropicIllegalUsageUpstream(t)
	defer up.Close()
	// KindOK 事件默认不投递（NeedsOKEvents=false）⇒ 显式给一条 kind=ok 规则，让
	// 「BASE 会 MarkResult」这件事在 sink 上**可见**（否则本用例在 BASE 上也绿，
	// 判别力归零）。
	p := newTestProxyRules(t, up.URL, domain.FormatAnthropic,
		domain.Rule{Name: "ok-recover", Enabled: true, Priority: 5,
			When: domain.RuleWhen{Kind: new("ok")},
			Then: domain.RuleThen{Throttle: &domain.ThrottleAction{
				Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(60 * 1000)),
			}}},
	)
	require.Zero(t, p.sched.RuleEventsSubmitted(), "前提：本请求之前没有规则事件")
	rec, flow := wireObserverHarness(t, p)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"gpt-4o","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	recorder := httptest.NewRecorder()
	p.HandleAnthropic(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code, "上游 200：这条腿是成功出口，不是失败分类")

	require.Equal(t, int64(1), rejectedOf(NewDispatchObserverStats(p)),
		"真实车道的非法 outcome 恰计数一次（不静默）")
	require.Empty(t, flow.snapshot(), "拒收不产 flow 事实")
	require.Zero(t, rec.GlobalInflight(), "拒收消费 pin：请求结束后 GlobalInflight 归零")
	p.sched.FlushRules()
	require.Empty(t, testHealthSink.throttles(),
		"非法 outcome 永不 MarkResult：health sink 必须 0 次（BASE 会收到 ok/recover 事件）")
	require.Zero(t, p.sched.RuleEventsSubmitted(), "拒收在 MarkResult 之前 return：规则事件也零提交")
}

// --- A3：端到端（真实上游 304 + 真实流式 chat 走完整 pipeline）---

// TestRejectedDispatchDoesNotPinTheRecorder 复现「pin 泄漏」的真实车道：
// 真实 httptest 上游回 304、真实流式 chat 请求走完整 pipeline ⇒
// `observeDispatchFailure` 在分类缝拒收。请求结束后 pin 必须已归还：
//   - `GlobalInflight()==0`；
//   - `CloseWithContext(ctx1s)` 返回 nil 且 elapsed < 1s（**不靠 sleep**：1s 是
//     上界而不是等待时长，钉死的 inflight 会让它在 1s 后返回 ctx.Err()）；
//   - `observation_rejected>=1`（拒收不静默）。
//
// BASE 上这条用例红：GlobalInflight=1，CloseWithContext 返回 context deadline
// exceeded。
func TestRejectedDispatchDoesNotPinTheRecorder(t *testing.T) {
	up := fakeUpstreamStatus(t, http.StatusNotModified, "")
	defer up.Close()
	p := newTestProxy(t, up.URL, 1)
	p.cfg.FailoverAttempts = 1
	rec, flow := wireObserverHarness(t, p)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	recorder := httptest.NewRecorder()
	p.HandleChat(recorder, req)

	require.EqualValues(t, 0, rec.GlobalInflight(),
		"上游 304 的拒收必须消费 dispatch pin（BASE 泄漏 1 位）")
	require.GreaterOrEqual(t, rejectedOf(NewDispatchObserverStats(p)), int64(1),
		"304 在分类缝被 Validate 拒收：计数必须 +1")
	require.Empty(t, flow.snapshot(), "拒收不产 flow 事实（已知限制）")

	start := time.Now()
	cctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, rec.CloseWithContext(cctx), "inflight 归零后停机排空不再被钉死")
	require.Less(t, time.Since(start), time.Second, "归零通告必须立即兑现（不是等到 ctx 到期）")
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/pkg/logx"
)

func TestDispatchScopeOwnership(t *testing.T) {
	p := &Proxy{}
	var outcomes []AttemptOutcome
	p.pipelineFlowAppend = func(o AttemptOutcome) { outcomes = append(outcomes, o) }
	first, second := foldCompletionAttempt(1, nil), foldCompletionAttempt(2, new(int64(7)))
	first.AttemptID, first.AccountID = "req-x:1", 7
	ctx, d := p.beginDispatch(t.Context(), &api.Selection{}, first, nil, domain.EgressPin{ProxyID: 8})
	require.NotNil(t, d, "quality disabled still owns a dispatch")
	defer d.abandon()
	owner := reflect.TypeOf(d).Elem()
	field, ok := owner.FieldByName("attempt")
	require.True(t, ok, "identity must be the canonical attempt, not a mutable result")
	require.Equal(t, reflect.TypeFor[api.Attempt](), field.Type)
	for i := range owner.NumField() {
		require.NotEqual(t, reflect.TypeFor[AttemptOutcome](), owner.Field(i).Type)
	}
	require.Same(t, d, dispatchFromContext(ctx))
	require.Equal(t, domain.EgressPin{ProxyID: 8}, d.pin)
	require.Nil(t, d.handoff)
	carryStreamUsage(ctx, AttemptUsage{InputTokens: 6}, new(int64(0)))
	p.observeDispatchFailure(d, dispatchFailureOutcome(pipelineBase(first), 502, false, false), false)
	_, next := p.beginDispatch(t.Context(), &api.Selection{}, second, nil, domain.EgressPin{})
	require.NotNil(t, next)
	defer next.abandon()
	require.NotSame(t, d, next)
	require.Nil(t, next.handoff)
	p.observeDispatchFailure(next, dispatchFailureOutcome(pipelineBase(second), 503, false, false), false)
	require.Len(t, outcomes, 2)
	require.Equal(t, AttemptUsage{InputTokens: 6}, outcomes[0].Usage)
	require.Equal(t, new(int64(0)), outcomes[0].Timing.TTFTMS)
	require.Zero(t, outcomes[1].Usage)
	require.Nil(t, outcomes[1].Timing.TTFTMS)
}

func TestDispatchScopeHandoffMergesEvidence(t *testing.T) {
	ctx, d := (&Proxy{}).beginDispatch(t.Context(), &api.Selection{}, foldCompletionAttempt(1, nil), nil, domain.EgressPin{})
	require.NotNil(t, d)
	defer d.abandon()
	require.Nil(t, d.handoff)
	wsPressure{}.carry(ctx)
	require.Nil(t, d.handoff)
	pressure := wsPressure{reason: "read", wait: time.Second}
	pressure.carry(ctx)
	d.handoff.recognized = true
	responseDelivery{scope: d}.handoff(streamReturn{route: routeHeartbeat}, false, wsPressure{}, AttemptUsage{}, nil)
	require.True(t, d.handoff.recognized)
	require.Equal(t, routeHeartbeat, d.handoff.stream.route)
	require.Equal(t, pressure, d.handoff.pressure)
}

func TestDispatchIdentityProjection(t *testing.T) {
	p := &Proxy{}
	a := foldCompletionAttempt(2, new(int64(7)))
	a.MappedModel = "mapped"
	ctx, d := p.beginDispatch(t.Context(), &api.Selection{}, a, nil, domain.EgressPin{})
	require.NotNil(t, d)
	defer d.abandon()
	want := AttemptOutcome{
		ID: "req-x:2", RouteClassID: RouteClassID(strings.Repeat("a", 64)), QualityClassID: QualityClassID(strings.Repeat("b", 64)),
		Fingerprint: CandidateFingerprint(strings.Repeat("c", 64)), TemplateID: 3, AccountID: 9,
		RequestedModel: "gpt-4o", MappedModel: "mapped", CallerCategory: CallerChat, OperationTag: "chat_completions",
		Ordinal: 2, Lane: LanePrimary, Generation: 5, IdentityRevision: 4, PreviousAttemptID: new(AttemptID("req-x:1")),
	}
	require.Equal(t, want, pipelineBase(a))
	own := AttemptOutcome{CallerCategory: CallerCodexHTTP, OperationTag: "responses", Result: ResultFailed, Usage: AttemptUsage{InputTokens: 3}}
	want.CallerCategory, want.OperationTag, want.Result, want.Usage = CallerCodexHTTP, "responses", ResultFailed, AttemptUsage{InputTokens: 3}
	require.Equal(t, own, mergeDispatchBase(t.Context(), own))
	require.Equal(t, want, mergeDispatchBase(ctx, own))
	// The observer only needs keys. A second hop must not materialize its predecessor on entry.
	allocs := func(a api.Attempt) float64 {
		return testing.AllocsPerRun(100, func() {
			_, d := p.beginDispatch(t.Context(), &api.Selection{}, a, nil, domain.EgressPin{})
			d.abandon()
		})
	}
	require.Equal(t, allocs(foldCompletionAttempt(1, nil)), allocs(a))
}

func TestDispatchScopeSize(t *testing.T) {
	_, d := (&Proxy{}).beginDispatch(t.Context(), &api.Selection{}, foldCompletionAttempt(1, nil), nil, domain.EgressPin{})
	require.NotNil(t, d)
	defer d.abandon()
	ownerBytes := reflect.TypeOf(d).Elem().Size()
	stateBytes, metaBytes := reflect.TypeFor[attemptState]().Size(), reflect.TypeFor[reqMeta]().Size()
	sampleBytes := reflect.TypeFor[codexStreamSample]().Size()
	t.Logf("owner=%d, attemptState=%d, reqMeta=%d, codexStreamSample=%d", ownerBytes, stateBytes, metaBytes, sampleBytes)
	require.LessOrEqual(t, ownerBytes, uintptr(352))
	require.LessOrEqual(t, stateBytes, uintptr(136))
	require.LessOrEqual(t, metaBytes, uintptr(320))
	// The frame callback captures one heap sample per stream, even on success.
	require.LessOrEqual(t, sampleBytes, uintptr(160))
}

type handledPipelineAttempt struct{}

func (handledPipelineAttempt) call(context.Context, http.ResponseWriter, *http.Request, string, int64, time.Time, *api.Selection, string, []byte, attemptState) (int, []byte, http.Header, bool, error) {
	return http.StatusOK, nil, nil, true, nil
}

type rejectedPipelineAttempt struct {
	code int
	body []byte
}

func (a rejectedPipelineAttempt) call(context.Context, http.ResponseWriter, *http.Request, string, int64, time.Time, *api.Selection, string, []byte, attemptState) (int, []byte, http.Header, bool, error) {
	return a.code, a.body, nil, false, nil
}

func TestPipelineObserver_observedPreResponseLeavesCleanupToFailover(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := newTestProxy(t, up.URL, 1)
	sel, plan, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-1", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	// the threaded settle value and the session derivation coincide.
	current, ok := plan.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, attempt, current)
	flowCalls := 0
	p.pipelineFlowAppend = func(outcome AttemptOutcome) {
		require.Equal(t, AttemptID(attempt.AttemptID), outcome.ID)
		require.EqualValues(t, attempt.Ordinal, outcome.Ordinal)
		flowCalls++
	}
	observer, owns := p.pipelineObserver(sel, attempt, p.pipelineFlowAppend)
	require.True(t, owns)
	require.Nil(t, observer.markHealth, "failover classification remains the single MarkResult owner")
	require.Nil(t, observer.release, "failover retry/finish remains the single lease release owner")
	outcome := dispatchFailureOutcome(pipelineBase(attempt), 429, false, false)
	require.NoError(t, observer.Complete(outcome, nil))
	require.Equal(t, 1, flowCalls)
	runtime, ok := p.sched.Runtime(sel.AccountID)
	require.True(t, ok)
	require.Equal(t, int64(1), runtime.Concurrency, "observer must leave the lease to failover cleanup")
	p.cfg.FailoverAttempts = 1
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	p.failoverLoopWithPlan(req.Context(), httptest.NewRecorder(), req, domain.FormatOpenAIChat, "req-1", 10, time.Now(), "gpt-4o", nil, sel, plan, attempt, attemptState{}, rejectedPipelineAttempt{code: 429}, &httpSink{}, false)
	runtime, ok = p.sched.Runtime(sel.AccountID)
	require.True(t, ok)
	require.Zero(t, runtime.Concurrency, "observed exhaustion has one pipeline release owner")
}

func TestFailoverPipeline_observed4xxPreservesFinishAndMarkResult(t *testing.T) {
	testHealthSink.reset()
	up := fakeUpstreamStatus(t, 401, `{"error":{"message":"balance"}}`)
	defer up.Close()
	p := newTestProxyRules(t, up.URL, domain.FormatOpenAIChat,
		domain.Rule{Name: "balance-401", Enabled: true, Priority: 10,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(401)},
			Then: domain.RuleThen{Throttle: &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(60 * 1000))}, ResponseCode: new(502), CustomMessage: new("upstream rejected request")}},
	)
	sel, plan, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-4xx", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	// the threaded settle value and the session derivation coincide.
	current, ok := plan.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, attempt, current)
	flowCalls := 0
	p.pipelineFlowAppend = func(AttemptOutcome) { flowCalls++ }
	observer, owns := p.pipelineObserver(sel, attempt, p.pipelineFlowAppend)
	require.True(t, owns)
	require.Nil(t, observer.markHealth)
	require.Nil(t, observer.release)
	// The observer is never completed by hand: the failover loop owns the
	// exactly-one completion for every plan-backed dispatch.

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	p.failoverLoopWithPlan(req.Context(), rec, req, domain.FormatOpenAIChat, "req-4xx", 10, time.Now(), "gpt-4o", nil, sel, plan, attempt, attemptState{}, rejectedPipelineAttempt{code: 401, body: []byte(`{"error":{"message":"balance"}}`)}, &httpSink{}, false)

	require.Equal(t, 1, flowCalls, "the loop observes the failed dispatch exactly once")
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Contains(t, rec.Body.String(), "upstream rejected request")
	p.sched.FlushRules()
	require.Len(t, testHealthSink.throttlesFor(sel.AccountID), 1, "observed 4xx has one MarkResult owner")
	runtime, ok := p.sched.Runtime(sel.AccountID)
	require.True(t, ok)
	require.Zero(t, runtime.Concurrency, "observed 4xx finish releases once")
}

func TestFailoverPipeline_handledTruePerformsNoSharedCleanup(t *testing.T) {
	p := &Proxy{}
	p.pipelineFlowAppend = func(AttemptOutcome) { t.Fatal("handled attempt must not append flow") }
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	// the session and attempt thread by value — zero values here prove
	// a handled terminal performs no shared cleanup without any identity.
	p.failoverLoopWithPlan(req.Context(), httptest.NewRecorder(), req, "chat", "req-handled", 1, time.Now(), "gpt-4o", nil, &api.Selection{}, scheduler.AttemptPlan{}, scheduler.Attempt{}, attemptState{}, handledPipelineAttempt{}, &httpSink{}, false)
}

// TestPipelineObserverIllegalOutcomeIsLoggedNotDropped 非法 outcome 的丢弃必须可
// 观测，但控制流不变：AttemptObserver.Complete 先用 Validate 拒收，旧实现
// `_ = ...` 把这条事实静默吞掉——「类型层占位编码」一度正是这样制造非法 outcome
// 并被无声丢弃的（H7 现场），事后只剩「数字对不上」。
//
// 用例构造零业务帧 + failed + status 0 + sent_ambiguous（BusinessFrameSent=false
// ⇒ Validate 拒收），断言：记录一次 Warn（account_id/result/commit/错误文本）、
// 不 panic、不阻断。
//
// 拒收出口在本切片（spec `dispatch-observation-release` D2）收敛成**一个点 + 一条
// 分类缝**，痕迹仍是**同一份**计数与 Warn：① `observeDispatchOutcome`（handled=true
// 终态的收敛点：有 owner 观测走 Complete/Cancel 裁决，无 owner 观测走 Validate）；
// ② `observeDispatchFailure` 的两条出口（handled=false 分类缝的 Complete/Cancel——
// 上游状态码原样进来，1xx/3xx/>599 会被 Validate 拒收）。codex / search 出口不再
// 自带 Validate 早退，它们进 ① 并被 `observation_outlet_gate_test.go` 的 AST 门钉住。
//
// D1 之后「拒收」也是收尾：同一次 dispatch 的 pin 被消费 ⇒ 同一 observer 上再来一个
// 合法终态是 no-op（旧用例末尾断言的「随后合法 outcome 仍正常完成」因此按 dispatch
// 语义改写为「新的 dispatch 照旧完整记录」）。
func TestPipelineObserverIllegalOutcomeIsLoggedNotDropped(t *testing.T) {
	logOut := filepath.Join(t.TempDir(), "warn.log")
	logger, err := logx.New("warn", logOut)
	require.NoError(t, err)
	// 先关 sink 再让 t.TempDir 清理：不关闭的话 Windows 删不掉日志文件。
	t.Cleanup(func() { require.NoError(t, logger.Close()) })
	p := &Proxy{log: logger}

	base := AttemptOutcome{
		ID: AttemptID("attempt-1"), RouteClassID: RouteClassID("rc-1"), QualityClassID: QualityClassID("qc-1"),
		Fingerprint: CandidateFingerprint("fp-1"), TemplateID: 3, AccountID: 42,
		RequestedModel: "gpt-4o", MappedModel: "gpt-4o",
		CallerCategory: CallerChat, OperationTag: OperationTag(domain.OpChatCompletions),
		Ordinal: 1, IdentityRevision: 1, Lane: LanePrimary, Generation: 1,
	}
	illegal := base
	illegal.Result = ResultFailed
	illegal.HTTPStatus = 0
	illegal.Commit = CommitSentAmbiguous
	illegal.BusinessFrameSent = false // 非法：sent_ambiguous 要求业务帧已下行
	illegal.Terminal = true
	require.Error(t, illegal.Validate(), "前提：该 outcome 必须非法（零业务帧 + sent_ambiguous）")

	var flow []AttemptOutcome
	obs := NewAttemptObserver(nil, nil, func(o AttemptOutcome) { flow = append(flow, o) }, nil)
	ctx := context.WithValue(context.Background(), ctxKeyDispatch{}, &dispatchScope{observer: obs})

	p.observeDispatchOutcome(ctx, illegal, nil) // 不 panic、不阻断
	require.Empty(t, flow, "非法 outcome 仍被丢弃（控制流不变：不向上传播、不落 flow）")
	stats := NewDispatchObserverStats(p)
	require.Equal(t, "dispatch-observer", stats.Name(), "运维面的 worker 名（kebab-case，先例 auth-sync/quality-sync）")
	require.Equal(t, int64(1), rejectedOf(stats), "被拒的尝试必须计数（/api/admin/ops/workers 可读）")

	// ② codex 出口：本切片起它**不再**自带 Validate 早退，直接进收敛点（D2）；
	// 痕迹与上面同源（计数 + 同一句 Warn）。
	emitCodexOutcome(ctx, p, &api.Selection{}, illegal, nil)
	require.Equal(t, int64(2), rejectedOf(stats),
		"codex 出口的拒收也必须计数（否则该出口的诊断面恒 0，承诺兑现不了）")
	require.Empty(t, flow, "拒收仍 return：不落 flow、不惊动观测器")

	// ③ search 出口：与 codex 同形（不经自己的前置校验，交收敛点裁决），
	// 同一个实现 = 同一个计数与同一句 Warn。
	emitSearchOutcome(ctx, p, &api.Selection{}, illegal, rule.KindOK, "")
	require.Equal(t, int64(3), rejectedOf(stats),
		"search 出口的拒收也必须计数（否则「计数 = 观测面拒收总数」在这里开洞）")
	require.Empty(t, flow, "拒收仍 return：不落 flow、不惊动观测器")

	// ④ handled=false 分类缝的两条出口（observeDispatchFailure 的 Complete/Cancel）。
	// Complete 侧今日**可达**（不是理论缺口）：流式站点共 10 处 / 8 个文件调
	// streamUpstreamStatus，它只归一 2xx-非-200（3xx 原样透传），images 非流式更连归一
	// 都不做（ImagesRaw 的 resp.StatusCode 原样 return），而 Validate 拒收 1xx/3xx/>599
	// ⇒ 今天可达的只有 3xx（如 304）与 >599，上游一个 304 就能让该尝试在 flow/quality
	// 面上彻底消失。**1xx 不可达是判据、不是免责**：net/http 的 Transport 把非终态 1xx
	// 在读响应头循环里直接丢弃（只剩 101 是终态，协议升级不在这条路上）⇒ Validate 的
	// 1xx 半边是防御腿。（非流式 chat/responses 不走这条腿：rawJSON 把「非 200 且 <400」
	// 归一 502。）
	p.observeDispatchFailure(&dispatchScope{observer: obs},
		dispatchFailureOutcome(base, http.StatusNotModified, false, true), false)
	require.Equal(t, int64(4), rejectedOf(stats),
		"分类缝的 Complete 拒收也必须计数（上游 3xx 会走到这里）")
	require.Empty(t, flow, "拒收仍不落 flow（控制流不变：不向上传播）")

	// Cancel 侧：outcome 由合法 base + 固定编码构造（client_cancel/not_sent/terminal
	// 恒合法），唯一能让 Validate 拒收的是防御性的非法 carried usage（提取侧已钳
	// 非负 ⇒ 这条腿是防御腿，但仍不许静默）。
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	carryStreamUsage(cancelled, AttemptUsage{InputTokens: -1}, nil)
	p.observeDispatchFailure(dispatchFromContext(cancelled),
		dispatchFailureOutcome(base, 0, dispatchClientCancel(cancelled, 0), true), false)
	require.Equal(t, int64(5), rejectedOf(stats),
		"分类缝的 Cancel 拒收也必须计数（不许再出现第二处 `_ =` 静默吞掉）")
	require.Empty(t, flow, "拒收仍不落 flow")

	// D1：上面每条拒收都已把该 dispatch 的 pin 消费掉 ⇒ 同一个 observer 上再来一个
	// 合法终态是 no-op（pin 恰好一次，否则 GlobalInflight 会被减成负数）。
	p.observeDispatchOutcome(ctx, wsOutcomeForSuccess(base, nil, usageTuple{}), nil)
	require.Empty(t, flow, "同一 dispatch 的 pin 已被拒收消费：后续合法终态是 no-op")
	require.Equal(t, int64(5), rejectedOf(stats), "no-op 终态不得计数")

	// 拒收不毒化观测面本身：**新的** dispatch 照旧完整记录（「恰好一次」按 dispatch
	// 计价，不是按 observer 实例计价）。
	fresh := NewAttemptObserver(nil, nil, func(o AttemptOutcome) { flow = append(flow, o) }, nil)
	freshCtx := context.WithValue(context.Background(), ctxKeyDispatch{}, &dispatchScope{observer: fresh})
	p.observeDispatchOutcome(freshCtx, wsOutcomeForSuccess(base, nil, usageTuple{}), nil)
	require.Len(t, flow, 1, "新的 dispatch 照旧完整记录（拒收只收尾自己那一次）")
	require.Equal(t, int64(5), rejectedOf(stats), "合法 outcome 不得增加被拒计数")

	data, err := os.ReadFile(logOut)
	require.NoError(t, err)
	logged := string(data)
	require.Contains(t, logged, "dispatch observation rejected outcome", "非法 outcome 必须留痕（不静默）")
	require.Equal(t, 5, strings.Count(logged, "dispatch observation rejected outcome"),
		"拒收共用同一份实现 ⇒ 五条 Warn 文案相同（不各写一句）")
	require.Contains(t, logged, `"account_id":42`, "告警必须可定位到账号")
	require.Contains(t, logged, `"result":"failed"`)
	require.Contains(t, logged, `"result":"client_cancel"`, "取消出口的 Warn 与 Complete 出口同一字段集")
	require.Contains(t, logged, `"commit":"sent_ambiguous"`)
	require.Contains(t, logged, "sent_ambiguous requires BusinessFrameSent", "告警必须带 Validate 的错误文本")
	require.Contains(t, logged, "3xx status not allowed", "分类缝的 3xx 拒收带 Validate 错误文本")
	require.Contains(t, logged, "usage tokens must be >=0", "取消出口的拒收同样带 Validate 错误文本")
}

// TestPipelineObserverRejectedCountsWithoutLogger 计数与 Warn 解耦：logger 未
// 装配时仍然计数（运维面 /api/admin/ops/workers 是唯一读点，不能因为没日志
// 就看不见），且拒绝不改变控制流（不 panic、不向上传播）。
func TestPipelineObserverRejectedCountsWithoutLogger(t *testing.T) {
	base := AttemptOutcome{
		ID: AttemptID("attempt-1"), RouteClassID: RouteClassID("rc-1"), QualityClassID: QualityClassID("qc-1"),
		Fingerprint: CandidateFingerprint("fp-1"), TemplateID: 3, AccountID: 42,
		RequestedModel: "gpt-4o", MappedModel: "gpt-4o",
		CallerCategory: CallerChat, OperationTag: OperationTag(domain.OpChatCompletions),
		Ordinal: 1, IdentityRevision: 1, Lane: LanePrimary, Generation: 1,
	}
	illegal := base
	illegal.Result = ResultFailed
	illegal.Commit = CommitSentAmbiguous
	illegal.BusinessFrameSent = false // 非法：sent_ambiguous 要求业务帧已下行
	illegal.Terminal = true
	require.Error(t, illegal.Validate(), "前提：该 outcome 必须非法")

	p := &Proxy{} // 无 logger、无 sched
	stats := NewDispatchObserverStats(p)
	require.Zero(t, rejectedOf(stats))

	reject := func() {
		obs := NewAttemptObserver(nil, nil, nil, nil)
		ctx := context.WithValue(context.Background(), ctxKeyDispatch{}, &dispatchScope{observer: obs})
		p.observeDispatchOutcome(ctx, illegal, nil)
	}
	reject()
	require.Equal(t, int64(1), rejectedOf(stats))
	reject()
	require.Equal(t, int64(2), rejectedOf(stats))
}

// rejectedOf 经 handler.StatsProvider 形态读计数：proxy 没有 public 访问器，
// 这也是测试侧唯一允许的读取路径（与运维面同一条接缝）。
func rejectedOf(s *DispatchObserverStats) int64 {
	return s.Stats().(dispatchObserverStats).Rejected
}

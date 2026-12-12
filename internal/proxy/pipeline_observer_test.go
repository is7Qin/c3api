// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		scheduler.AttemptPlanIdentity{RequestID: "req-1", UserID: 1})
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
	p.failoverLoopWithPlan(httptest.NewRecorder(), req, domain.FormatOpenAIChat, "req-1", 10, time.Now(), "gpt-4o", nil, sel, plan, attempt, attemptState{}, rejectedPipelineAttempt{code: 429}, &httpSink{}, false)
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
		scheduler.AttemptPlanIdentity{RequestID: "req-4xx", UserID: 1})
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
	p.failoverLoopWithPlan(rec, req, domain.FormatOpenAIChat, "req-4xx", 10, time.Now(), "gpt-4o", nil, sel, plan, attempt, attemptState{}, rejectedPipelineAttempt{code: 401, body: []byte(`{"error":{"message":"balance"}}`)}, &httpSink{}, false)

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
	p.failoverLoopWithPlan(httptest.NewRecorder(), req, "chat", "req-handled", 1, time.Now(), "gpt-4o", nil, &api.Selection{}, scheduler.AttemptPlan{}, scheduler.Attempt{}, attemptState{}, handledPipelineAttempt{}, &httpSink{}, false)
}

// TestPipelineObserverIllegalOutcomeIsLoggedNotDropped 非法 outcome 的丢弃必须可
// 观测，但控制流不变：AttemptObserver.Complete 先用 Validate 拒收，旧实现
// `_ = ...` 把这条事实静默吞掉——「类型层占位编码」一度正是这样制造非法 outcome
// 并被无声丢弃的（H7 现场），事后只剩「数字对不上」。
//
// 用例构造零业务帧 + failed + status 0 + sent_ambiguous（BusinessFrameSent=false
// ⇒ Validate 拒收），断言：记录一次 Warn（account_id/result/commit/错误文本）、
// 不 panic、不阻断（非法丢弃不毒化观测器，随后的合法 outcome 仍正常完成）。
//
// 四个拒收出口都必须留下**同一份**痕迹（计数 + 同一句 Warn）：①
// observeDispatchOutcome 的 Complete 拒收；② codex 出口 emitCodexOutcome 与
// ③ search 出口 emitSearchOutcome 自己的 Validate 早退（都不经 AttemptObserver，
// 过去既不计数也不 Warn ⇒ 诊断面的 observationRejected 在该出口结构性恒 0，有
// 断言、无实现）；④ observeDispatchFailure 的两条出口（handled=false 分类缝的
// Complete/Cancel——上游状态码原样进来，1xx/3xx/>599 会被 Validate 拒收）。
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
	ctx := context.WithValue(context.Background(), ctxKeyDispatch{}, &dispatchObservation{observer: obs, base: base})

	p.observeDispatchOutcome(ctx, illegal, nil) // 不 panic、不阻断
	require.Empty(t, flow, "非法 outcome 仍被丢弃（控制流不变：不向上传播、不落 flow）")
	stats := NewDispatchObserverStats(p)
	require.Equal(t, "dispatch-observer", stats.Name(), "运维面的 worker 名（kebab-case，先例 auth-sync/quality-sync）")
	require.Equal(t, int64(1), rejectedOf(stats), "被拒的尝试必须计数（/api/admin/ops/workers 可读）")

	// ② codex 出口的 Validate 早退：不经 AttemptObserver，痕迹必须与上面同源。
	emitCodexOutcome(ctx, p, &api.Selection{}, illegal, nil)
	require.Equal(t, int64(2), rejectedOf(stats),
		"codex 出口的 Validate 早退也必须计数（否则该出口的诊断面恒 0，承诺兑现不了）")
	require.Empty(t, flow, "早退仍 return：不落 flow、不惊动观测器")

	// ③ search 出口的 Validate 早退：与 codex 同形（自己先 Validate 再交观测器），
	// 同一个实现 = 同一个计数与同一句 Warn。
	emitSearchOutcome(ctx, p, &api.Selection{}, illegal, rule.KindOK, "")
	require.Equal(t, int64(3), rejectedOf(stats),
		"search 出口的 Validate 早退也必须计数（否则「计数 = 观测面拒收总数」在这里开洞）")
	require.Empty(t, flow, "早退仍 return：不落 flow、不惊动观测器")

	// ④ handled=false 分类缝的两条出口（observeDispatchFailure 的 Complete/Cancel）。
	// Complete 侧今日**可达**（不是理论缺口）：流式站点共 10 处 / 8 个文件调
	// streamUpstreamStatus，它只归一 2xx-非-200（3xx 原样透传），images 非流式更连归一
	// 都不做（ImagesRaw 的 resp.StatusCode 原样 return），而 Validate 拒收 1xx/3xx/>599
	// ⇒ 今天可达的只有 3xx（如 304）与 >599，上游一个 304 就能让该尝试在 flow/quality
	// 面上彻底消失。**1xx 不可达是判据、不是免责**：net/http 的 Transport 把非终态 1xx
	// 在读响应头循环里直接丢弃（只剩 101 是终态，协议升级不在这条路上）⇒ Validate 的
	// 1xx 半边是防御腿。（非流式 chat/responses 不走这条腿：rawJSON 把「非 200 且 <400」
	// 归一 502。）
	p.observeDispatchFailure(ctx, &dispatchObservation{observer: obs, base: base}, http.StatusNotModified)
	require.Equal(t, int64(4), rejectedOf(stats),
		"分类缝的 Complete 拒收也必须计数（上游 3xx 会走到这里）")
	require.Empty(t, flow, "拒收仍不落 flow（控制流不变：不向上传播）")

	// Cancel 侧：outcome 由合法 base + 固定编码构造（client_cancel/not_sent/terminal
	// 恒合法），唯一能让 Validate 拒收的是防御性的非法 carried usage（提取侧已钳
	// 非负 ⇒ 这条腿是防御腿，但仍不许静默）。
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	p.observeDispatchFailure(cancelled,
		&dispatchObservation{observer: obs, base: base, carriedUsage: AttemptUsage{InputTokens: -1}}, 0)
	require.Equal(t, int64(5), rejectedOf(stats),
		"分类缝的 Cancel 拒收也必须计数（不许再出现第二处 `_ =` 静默吞掉）")
	require.Empty(t, flow, "拒收仍不落 flow")

	p.observeDispatchOutcome(ctx, wsOutcomeForSuccess(base, nil, usageTuple{}), nil)
	require.Len(t, flow, 1, "非法丢弃不得毒化观测器：随后的合法 outcome 仍正常完成")
	require.Equal(t, int64(5), rejectedOf(stats), "合法 outcome 不得增加被拒计数")

	data, err := os.ReadFile(logOut)
	require.NoError(t, err)
	logged := string(data)
	require.Contains(t, logged, "dispatch observation rejected outcome", "非法 outcome 必须留痕（不静默）")
	require.Equal(t, 5, strings.Count(logged, "dispatch observation rejected outcome"),
		"四处拒收共用同一份实现 ⇒ 五条 Warn 文案相同（不各写一句）")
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
		ctx := context.WithValue(context.Background(), ctxKeyDispatch{}, &dispatchObservation{observer: obs, base: base})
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

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_worker_test.go 钉住 worker 的语义（spec probe-conditions §5.2/§5.3/§7）：
//
//	TestRuleBusyIsSkipNotFail              忙 ⇒ 零状态行写入（不产生 ProbeResult）
//	TestLockBusyDoesNotAdvanceNextDue      锁失败 ⇒ 零状态行、零 AdvanceDueBulk
//	TestSkipAdvancesNextDue                预算/单飞跳过 ⇒ 恰好一次批量推进
//	TestSaveStateOnRealProbe               真探过才写状态格（含七事实列 + probed_at）
//	TestProbeRuleTargetsCorrupt           脏 targets ⇒ 只跳过那一条规则
//	TestWorkerRefreshesConditionsAtBatchEnd 批末只重算本 tick 真探过的账号
//	TestProbeRuleStatsCounters             八计数（A19）
//
// 用记账 fake 而不是真库：这里要断言的是「调了几次、参数是什么」，「零调用」这类
// 断言在 fake 上是精确的。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// fakeProbeRuleStore 是可注入行为的 worker 持久面 fake。
type fakeProbeRuleStore struct {
	mu sync.Mutex

	rules   []domain.ProbeRule
	corrupt map[int64]bool
	// labelsCorrupt 与 corrupt（targets 脏）**分开**：两个位的成因与处置都不同，
	// 共用一张表会让「worker 只跳过 targets 脏的规则」这类回归测不出来。
	labelsCorrupt map[int64]bool
	listErr       error
	due           []repository.DueRow
	dueErr        error
	// lockBusy 里的 ruleID 模拟「别的实例持锁」（ok=false）；lockErr 注入故障。
	lockBusy  map[int64]bool
	lockOK    bool
	lockErr   error
	lockCalls int

	saved        []domain.ProbeRuleState
	saveErr      error
	advanced     [][]repository.AdvanceDue
	advanceCalls int

	// captured 记录 DueAndMissing 收到的作用域与选择器（钉住 §3.2「必须带 owner
	// scope」与 §5.1「脏值绝不当空选择器」）。
	capturedScope   domain.AccountScope
	capturedTargets domain.ProbeTargets
	capturedLimit   int
	capturedRev     int64
	dueCalls        int

	// states 是 ListProbeRuleStates 的返回（脏规则推进到期用）；statesErr 注入故障。
	states    []domain.ProbeRuleState
	statesErr error
	// stateQueries 记录 ListProbeRuleStates 收到的 query。
	stateQueries []repository.ProbeRuleStateQuery

	// refreshCalls 记录 RefreshProbeConditions 调用；refreshDeleted 是返回的删除行数。
	refreshCalls   [][]int64
	refreshDeleted int64
	refreshErr     error

	// lockCh 在每次 AcquireRuleTickLock 被调用时**非阻塞**投递一次（容量 1，
	// 只关心「至少发生过一次」）。用 channel 屏障替代 sleep 轮询（仓库红线 9）。
	lockCh chan struct{}
}

func (f *fakeProbeRuleStore) ListEnabledProbeRules(context.Context) ([]repository.ProbeRuleRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]repository.ProbeRuleRow, 0, len(f.rules))
	for _, rule := range f.rules {
		row := repository.ProbeRuleRow{Rule: rule}
		if f.corrupt[rule.ID] {
			row.Rule.Targets = domain.ProbeTargets{}
			row.Rule.TargetsCorrupt = true
			row.TargetsErr = errFakeTargetsCorrupt
		}
		if f.labelsCorrupt[rule.ID] {
			row.Rule.Labels = domain.ProbeLabels{}
			row.Rule.LabelsCorrupt = true
			row.LabelsErr = errFakeLabelsCorrupt
		}
		out = append(out, row)
	}
	return out, nil
}

func (f *fakeProbeRuleStore) DueAndMissing(_ context.Context, _ int64, ruleRevision int64, targets domain.ProbeTargets,
	ownerScope domain.AccountScope, _ time.Time, limit int) ([]repository.DueRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.capturedScope = ownerScope
	f.capturedTargets = targets
	f.capturedLimit = limit
	f.capturedRev = ruleRevision
	f.dueCalls++
	return f.due, f.dueErr
}

func (f *fakeProbeRuleStore) SaveState(_ context.Context, s domain.ProbeRuleState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return f.saveErr
	}
	f.saved = append(f.saved, s)
	return nil
}

func (f *fakeProbeRuleStore) AdvanceDueBulk(_ context.Context, rows []repository.AdvanceDue) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.advanceCalls++
	f.advanced = append(f.advanced, rows)
	return int64(len(rows)), nil
}

func (f *fakeProbeRuleStore) AcquireRuleTickLock(_ context.Context, ruleID int64) (func(), bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lockCalls++
	if f.lockCh != nil {
		select {
		case f.lockCh <- struct{}{}:
		default: // 已投递过，非阻塞
		}
	}
	if f.lockErr != nil {
		return nil, false, f.lockErr
	}
	if f.lockBusy[ruleID] || !f.lockOK {
		return nil, false, nil
	}
	return func() {}, true, nil
}

func (f *fakeProbeRuleStore) ListProbeRuleStates(_ context.Context, q repository.ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stateQueries = append(f.stateQueries, q)
	if f.statesErr != nil {
		return nil, 0, f.statesErr
	}
	return f.states, int64(len(f.states)), nil
}

func (f *fakeProbeRuleStore) RefreshProbeConditions(_ context.Context, accountIDs []int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCalls = append(f.refreshCalls, append([]int64(nil), accountIDs...))
	if f.refreshErr != nil {
		return 0, f.refreshErr
	}
	return f.refreshDeleted, nil
}

func (f *fakeProbeRuleStore) snap() (saved []domain.ProbeRuleState, advanceCalls int, advanced [][]repository.AdvanceDue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.ProbeRuleState(nil), f.saved...), f.advanceCalls,
		append([][]repository.AdvanceDue(nil), f.advanced...)
}

func (f *fakeProbeRuleStore) snapRefresh() [][]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]int64(nil), f.refreshCalls...)
}

func (f *fakeProbeRuleStore) snapDue() (domain.ProbeTargets, domain.AccountScope, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.capturedTargets, f.capturedScope, f.dueCalls
}

// fakeRuleProber 按 accountID 返回预设结果。
type fakeRuleProber struct {
	mu sync.Mutex
	// results 键 = accountID；缺失 = 该账号返回 errs[accountID]（再缺省 = 预算跳过）。
	results map[int64]domain.ProbeResult
	errs    map[int64]error
	calls   []int64
	// stats 与 worker 共享（生产里就是 Service 的那一份）。
	stats *probeRuleStats
}

func (f *fakeRuleProber) ProbeAccountForRule(_ context.Context, _ domain.ProbeRule, accountID int64) (*domain.ProbeResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, accountID)
	f.mu.Unlock()
	if err, ok := f.errs[accountID]; ok {
		return nil, err
	}
	res, ok := f.results[accountID]
	if !ok {
		return nil, errProbeSkipBudget
	}
	return &res, nil
}

func (f *fakeRuleProber) called() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.calls...)
}

// probeRuleCounters 让 worker 与替身共享同一份计数（生产实现是 *Service）。
func (f *fakeRuleProber) probeRuleCounters() *probeRuleStats {
	if f.stats == nil {
		f.stats = &probeRuleStats{}
	}
	return f.stats
}

// testRule 是一条普通的启用规则。
func testRule() domain.ProbeRule {
	return domain.ProbeRule{
		ID: 11, OwnerUID: 0, Name: "r", Model: "m", Prompt: "answer 21",
		ExpectRegex: `^21$`, Format: domain.FormatOpenAIChat, Kind: domain.ProbeKindAnswer,
		Labels:    qualityLabelSpec(3),
		IntervalS: 60, Enabled: true, Revision: 3,
	}
}

// dueRow 构造一行 DueRow。`withState` 只影响 next_due_at 的取值：probe-facts-only
// 之后 `DueRow` 不再携带结论（outcome/reason 已从库中删除），「有没有有效状态行」
// 由未导出的 hasState 表达（见 repository 的 DueRow.HasState）。
func dueRow(accountID int64, withState bool) repository.DueRow {
	row := repository.DueRow{AccountID: accountID, IdentityRevision: 7, RuleRevision: 3}
	if withState {
		row.NextDueAt = time.Unix(0, 0)
	}
	return row
}

// TestRuleBusyIsSkipNotFail 是「忙是 skip 不是 fail」的锚点（spec §8.3）：
// ProbeAccountForRule 返回 skip 哨兵时**零状态行写入**。
//
// 「忙」被当成 fail 会让健康账号三轮刷成 degraded：一次排队失败落
// fail + reason="probe busy" 并 +1，而 account_answer_failures 不该被它推动
// ——但更糟的是「我们没探它，凭什么说它降智」。
func TestRuleBusyIsSkipNotFail(t *testing.T) {
	rule := testRule()
	store := &fakeProbeRuleStore{
		rules:  []domain.ProbeRule{rule},
		lockOK: true,
		due:    []repository.DueRow{dueRow(1, false), dueRow(2, false)},
	}
	// 两个账号都「忙」（fake 的默认行为就是返回 errProbeSkipBudget）。
	prober := &fakeRuleProber{}

	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	saved, advanceCalls, _ := store.snap()
	require.Empty(t, saved, "跳过**不得**写任何状态行（忙不是 fail）")
	require.Equal(t, []int64{1, 2}, prober.called(), "两个账号都被尝试过")
	require.Equal(t, 1, advanceCalls, "跳过必须推进 next_due_at——**恰好一次批量调用**，不是 N 次")
	require.Equal(t, int64(2), prober.stats.skippedBudget.Load(), "两次预算跳过必须计入 skipped_budget")
	require.Zero(t, prober.stats.skippedFlight.Load())
}

// TestLockBusyDoesNotAdvanceNextDue：AcquireRuleTickLock 返回 ok=false ⇒
// **零**状态行写入、**零** AdvanceDueBulk 调用、lock_missed +1。
//
// 与 skip 的语义**相反**：别的实例正在跑这条规则，它自己的 SaveState 会推进。
// 两个实例都推 = 时间被推两次。
func TestLockBusyDoesNotAdvanceNextDue(t *testing.T) {
	rule := testRule()
	store := &fakeProbeRuleStore{
		rules:    []domain.ProbeRule{rule},
		lockBusy: map[int64]bool{rule.ID: true}, // 另一个实例持锁
		lockOK:   true,
		due:      []repository.DueRow{dueRow(1, true)},
	}
	prober := &fakeRuleProber{results: map[int64]domain.ProbeResult{
		1: {Success: true, OutputPreview: "21"},
	}}

	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	require.Equal(t, 1, store.lockCalls, "必须真的尝试过抢锁")
	saved, advanceCalls, advanced := store.snap()
	require.Empty(t, saved, "锁忙 ⇒ 零状态行写入")
	require.Zero(t, advanceCalls, "锁忙 ⇒ **零** AdvanceDueBulk（时间不由本实例推进）")
	require.Empty(t, advanced)
	require.Empty(t, prober.called(), "锁忙 ⇒ 连探测都不该发生")
	require.Equal(t, int64(1), prober.stats.lockMissed.Load(), "锁被占必须在运维面可见")
}

// TestLockErrorDoesNotAdvanceNextDue：锁本身报错同样不推进（DB 故障时我们连
// 「哪些账号该到期」都不知道）。
func TestLockErrorDoesNotAdvanceNextDue(t *testing.T) {
	store := &fakeProbeRuleStore{
		rules:   []domain.ProbeRule{testRule()},
		lockErr: errors.New("pool exhausted"),
		due:     []repository.DueRow{dueRow(1, true)},
	}
	prober := &fakeRuleProber{}
	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	saved, advanceCalls, _ := store.snap()
	require.Empty(t, saved)
	require.Zero(t, advanceCalls)
	require.Empty(t, prober.called())
}

// TestSkipAdvancesNextDue：被跳过 ⇒ next_due_at 被推后到 now+tick，**不是**保持
// 原值；且 AdvanceDueBulk 被调用**恰好一次**（不是 N 次）。
//
// 饥饿环的锚点：跳过若不推进，该账号下一 tick 依然到期，永远排在固定子集后面。
func TestSkipAdvancesNextDue(t *testing.T) {
	rule := testRule()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeProbeRuleStore{
		rules:  []domain.ProbeRule{rule},
		lockOK: true,
		due:    []repository.DueRow{dueRow(1, true), dueRow(2, true), dueRow(3, true)},
	}
	prober := &fakeRuleProber{errs: map[int64]error{
		1: errProbeSkipBudget,
		2: errProbeSkipFlight,
		3: fmt.Errorf("%w: account 3 missing", errProbeLocalUnusable),
	}}

	w := newProbeRuleWorker(store, prober)
	w.now = func() time.Time { return now }
	w.Tick(context.Background())

	_, advanceCalls, advanced := store.snap()
	require.Equal(t, 1, advanceCalls, "**恰好一次**批量推进（不是每个账号一次）")
	require.Len(t, advanced, 1)
	require.Len(t, advanced[0], 3, "三个账号都被跳过 ⇒ 一行 batch 三条")

	for _, row := range advanced[0] {
		require.Equal(t, now.Add(tickPeriod), row.NextDue, "next_due_at 必须是 now+tick（不是保持原值）")
		require.Equal(t, int64(7), row.IdentityRevision, "identity_revision 必须来自**这一行**（B2）")
		require.Equal(t, int64(3), row.RuleRevision)
	}
	// 三种跳过原因分别计数（合并会让运维看不出处置路径）。
	require.Equal(t, int64(1), prober.stats.skippedBudget.Load())
	require.Equal(t, int64(1), prober.stats.skippedFlight.Load())
	require.Equal(t, int64(1), prober.stats.localUnusable.Load())
	require.Empty(t, store.snapRefresh(), "没有真探过的账号 ⇒ 不重算条件")
}

// TestSaveStateOnRealProbe：真探过的才写状态格，且 next_due_at 带 jitter；
// 七个事实列 + probed_at 必须一次写全（跳过路径不写 probed_at）。
func TestSaveStateOnRealProbe(t *testing.T) {
	rule := testRule()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeProbeRuleStore{
		rules:          []domain.ProbeRule{rule},
		lockOK:         true,
		due:            []repository.DueRow{dueRow(1, false)},
		refreshDeleted: 1,
	}
	prober := &fakeRuleProber{results: map[int64]domain.ProbeResult{
		1: {Success: true, OutputPreview: "21", LatencyMS: 120, StatusCode: 200},
	}}

	w := newProbeRuleWorker(store, prober)
	w.now = func() time.Time { return now }
	w.Tick(context.Background())

	saved, advanceCalls, _ := store.snap()
	require.Len(t, saved, 1)
	require.Zero(t, advanceCalls, "真探过的不进 skipped 批量")
	require.Equal(t, int64(1), saved[0].AccountID)
	require.Equal(t, int64(7), saved[0].IdentityRevision)
	require.Equal(t, int64(3), saved[0].RuleRevision)
	require.Equal(t, now, saved[0].ObservedAt)
	// 事实列（唯一写点由 SaveState 承载，worker 只负责把 Observe 的产物投影上去）。
	require.Equal(t, domain.ProbeConditionStatusTrue, saved[0].AvailabilityStatus)
	require.Equal(t, domain.ProbeConditionStatusTrue, saved[0].AssertionStatus)
	require.Equal(t, int64(120), saved[0].LatencyMS)
	require.Equal(t, 200, saved[0].StatusCode)
	require.Empty(t, saved[0].ErrorClass)
	require.False(t, saved[0].PreviewTruncated)
	require.NotNil(t, saved[0].ProbedAt, "真探测必须写 probed_at")
	require.Equal(t, now, *saved[0].ProbedAt)

	// next_due_at = now + interval + jitter（jitter 可正可负）。
	wantBase := now.Add(60 * time.Second)
	delta := saved[0].NextDueAt.Sub(wantBase)
	require.LessOrEqual(t, delta.Abs(), 30*time.Second,
		"next_due_at 必须落在 now+interval±span 内（span 至少一个 tick）")

	// 批末条件重算只针对真探过的账号；成功 ⇒ conditions_refreshed/Deleted 计数。
	refresh := store.snapRefresh()
	require.Len(t, refresh, 1)
	require.Equal(t, []int64{1}, refresh[0])
	require.Equal(t, int64(1), prober.stats.probed.Load())
	require.Equal(t, int64(1), prober.stats.conditionsRefreshed.Load())
	require.Equal(t, int64(1), prober.stats.conditionsDeleted.Load())
}

// TestHintIsFailNotSkip：真结论（含 fail）必须写状态格——不能把 fail 也当 skip。
func TestHintIsFailNotSkip(t *testing.T) {
	rule := testRule()
	store := &fakeProbeRuleStore{
		rules:  []domain.ProbeRule{rule},
		lockOK: true,
		due:    []repository.DueRow{dueRow(1, false)},
	}
	prober := &fakeRuleProber{results: map[int64]domain.ProbeResult{
		// 成功但答错 ⇒ fail + reason=""（唯一驱动降智的情形）。
		1: {Success: true, OutputPreview: "42"},
	}}
	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	saved, _, _ := store.snap()
	require.Len(t, saved, 1, "答错是观测事实，必须落状态行")
	require.Equal(t, domain.ProbeConditionStatusTrue, saved[0].AvailabilityStatus, "上游是好的")
	require.Equal(t, domain.ProbeConditionStatusFalse, saved[0].AssertionStatus, "只是答错了")
	require.Empty(t, saved[0].ErrorClass, "答错不产生错误文案")
	require.Equal(t, 1, saved[0].ConsecutiveAnswerFailures)
}

// TestRealErrorAlsoAdvancedNotJudged：真错（DB 故障等）只推进到期时刻，
// **不写判定列**——这不是探测结论，不该污染降智计数，也**不计入** local_unusable
// （那一格只留给确定性事实）。
func TestRealErrorAlsoAdvancedNotJudged(t *testing.T) {
	store := &fakeProbeRuleStore{
		rules:  []domain.ProbeRule{testRule()},
		lockOK: true,
		due:    []repository.DueRow{dueRow(1, false)},
	}
	prober := &fakeRuleProber{errs: map[int64]error{
		1: errors.New("service: db unavailable"),
	}}
	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	saved, advanceCalls, advanced := store.snap()
	require.Empty(t, saved, "真错不写判定列")
	require.Equal(t, 1, advanceCalls)
	require.Len(t, advanced[0], 1)
	require.Zero(t, prober.stats.localUnusable.Load(), "非确定性错误不得计入 local_unusable")
}

// TestDueAndMissingCarriesTargetsAndOwnerScope：worker 必须按**规则行**的 owner
// 物化账号集合（§3.2 禁止 context.Background() 现算），并把**规则的选择器**
// 原样传给 DueAndMissing（选择器是命中集的唯一事实源）。
func TestDueAndMissingCarriesTargetsAndOwnerScope(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ownerUID int64
		wantSet  bool
		wantUID  int64
	}{
		{"平台规则", 0, false, 0},
		{"供应商规则", 42, true, 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := testRule()
			rule.OwnerUID = tc.ownerUID
			rule.Targets = domain.ProbeTargets{Groups: []int64{5}, Accounts: []int64{9}}
			store := &fakeProbeRuleStore{rules: []domain.ProbeRule{rule}, lockOK: true}
			w := newProbeRuleWorker(store, &fakeRuleProber{})
			w.Tick(context.Background())

			targets, scope, calls := store.snapDue()
			require.Equal(t, 1, calls)
			require.Equal(t, tc.wantSet, scope.Set,
				"作用域必须来自规则 owner_uid（不是 tick 的 ctx）")
			require.Equal(t, tc.wantUID, scope.OwnerUID)
			require.Equal(t, rule.Targets, targets, "选择器必须原样传给 DueAndMissing")
		})
	}
}

// TestProbeRuleTargetsCorrupt 是 A19 的第一面（worker 侧）：
// 一条 targets 脏的规则**只跳过自己**，其它规则照跑，并且它的历史命中集到期被推进。
//
// fail-closed 的核心断言：脏规则**不得**调用 DueAndMissing——空选择器的语义是
// 「该 owner 名下全部账号」，把脏值当空选择器求解就是 fail-open。
func TestProbeRuleTargetsCorrupt(t *testing.T) {
	bad := testRule()
	bad.ID = 1
	good := testRule()
	good.ID = 2

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	store := &fakeProbeRuleStore{
		rules:   []domain.ProbeRule{bad, good},
		corrupt: map[int64]bool{bad.ID: true},
		lockOK:  true,
		due:     []repository.DueRow{dueRow(5, true)},
		// 脏规则的历史命中集：两条状态行（推进的对象）。
		states: []domain.ProbeRuleState{
			{RuleID: bad.ID, AccountID: 5, IdentityRevision: 7},
			{RuleID: bad.ID, AccountID: 6, IdentityRevision: 8},
		},
	}
	prober := &fakeRuleProber{results: map[int64]domain.ProbeResult{
		5: {Success: true, OutputPreview: "21"},
	}}

	w := newProbeRuleWorker(store, prober)
	w.now = func() time.Time { return now }
	w.Tick(context.Background())

	require.Equal(t, int64(1), prober.stats.targetsCorrupt.Load(),
		"脏规则必须计入 targets_corrupt")
	require.Equal(t, []int64{5}, prober.called(),
		"其它规则照跑（脏规则不占勾）")
	saved, _, _ := store.snap()
	require.Len(t, saved, 1, "只有干净规则写了状态行")

	// 脏规则的历史命中集到期被推进：恰好一次批量调用、两条。
	_, _, advanced := store.snap()
	require.Len(t, advanced, 1, "干净规则真探过 ⇒ 不进 skipped 批量；只有脏规则推进了一次")
	require.Len(t, advanced[0], 2)
	for _, row := range advanced[0] {
		require.Equal(t, bad.ID, row.RuleID)
		require.Equal(t, now.Add(tickPeriod), row.NextDue)
	}
	// **关键**：脏规则一次都没有走到 DueAndMissing；干净规则走了一次，且拿到的是
	// 它自己的选择器（不是空）。
	targets, _, calls := store.snapDue()
	require.Equal(t, 1, calls, "脏规则不得用它不可读的选择器去查询命中集")
	require.Equal(t, good.Targets, targets)
}

// TestProbeRuleLabelsCorruptSkipsRule 是 spec §5「worker 跳过该规则并计数」的锚点：
// 一条 **labels 脏**的规则只跳过自己，其它规则照跑，计数落进**独立的**
// `labels_corrupt`（不是 `targets_corrupt`——混用会让运维读到混成因的数字，
// 评审 I4）。
//
// 为什么「跳过」而不是「当成没有 label 继续探」：探测结果会写成状态行，而该规则的
// label 声明不可读意味着**读面无法解释这一行**（它的 label 集合不确定）；照跑会把
// 一条「不知道该怎么解释」的行写进库，且写进去之后没有任何信号。
func TestProbeRuleLabelsCorruptSkipsRule(t *testing.T) {
	bad := testRule()
	bad.ID = 1
	good := testRule()
	good.ID = 2

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	store := &fakeProbeRuleStore{
		rules:         []domain.ProbeRule{bad, good},
		labelsCorrupt: map[int64]bool{bad.ID: true},
		lockOK:        true,
		due:           []repository.DueRow{dueRow(5, true)},
		// 脏规则的历史命中集：两条状态行（到期推进的对象）。
		states: []domain.ProbeRuleState{
			{RuleID: bad.ID, AccountID: 5, IdentityRevision: 7},
			{RuleID: bad.ID, AccountID: 6, IdentityRevision: 8},
		},
	}
	prober := &fakeRuleProber{results: map[int64]domain.ProbeResult{
		5: {Success: true, OutputPreview: "21"},
	}}

	w := newProbeRuleWorker(store, prober)
	w.now = func() time.Time { return now }
	w.Tick(context.Background())

	require.Equal(t, int64(1), prober.stats.labelsCorrupt.Load(),
		"脏 labels 必须计入 labels_corrupt")
	require.Zero(t, prober.stats.targetsCorrupt.Load(),
		"labels 脏不得计入 targets_corrupt（两个独立位，评审 I4）")
	require.Equal(t, []int64{5}, prober.called(), "其它规则照跑（脏规则不占勾）")
	saved, _, _ := store.snap()
	require.Len(t, saved, 1, "只有干净规则写了状态行")

	// 脏规则的历史命中集到期被推进（与 targets 脏值同一条纪律：不假装探过）。
	_, _, advanced := store.snap()
	require.Len(t, advanced, 1)
	require.Len(t, advanced[0], 2)
	for _, row := range advanced[0] {
		require.Equal(t, bad.ID, row.RuleID)
	}

	// 关键：脏规则一次都没有走到 DueAndMissing（它的选择器可能完全可读，但
	// 跳过判据在**标签**上，与选择器无关）。
	targets, _, calls := store.snapDue()
	require.Equal(t, 1, calls)
	require.Equal(t, good.Targets, targets)
}

// TestWorkerRefreshesConditionsAtBatchEnd：批末只重算**本 tick 真探过**的账号
// （跳过/失败的不参与），且刷新失败不进错误路径（只是少记一次计数）。
func TestWorkerRefreshesConditionsAtBatchEnd(t *testing.T) {
	rule := testRule()
	store := &fakeProbeRuleStore{
		rules:  []domain.ProbeRule{rule},
		lockOK: true,
		due:    []repository.DueRow{dueRow(1, false), dueRow(2, false)},
	}
	prober := &fakeRuleProber{
		results: map[int64]domain.ProbeResult{1: {Success: true, OutputPreview: "21"}},
		errs:    map[int64]error{2: errProbeSkipFlight},
	}
	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	refresh := store.snapRefresh()
	require.Len(t, refresh, 1, "一次批量刷新（不是逐账号）")
	require.Equal(t, []int64{1}, refresh[0], "只有真探过的账号参与重算")

	// 刷新失败：不影响 tick（不 panic、不写更多东西），只是计数不动。
	store.refreshErr = errors.New("db down")
	prober.stats.conditionsRefreshed.Store(0)
	prober.calls = nil
	store.saved = nil
	store.refreshCalls = nil
	w.Tick(context.Background())
	require.Zero(t, prober.stats.conditionsRefreshed.Load(),
		"刷新失败只体现为计数差额（§5.3 best-effort）")
}

// TestProbeRuleStatsCounters 是 A19 的主体：八个计数一次覆盖。
func TestProbeRuleStatsCounters(t *testing.T) {
	okRule := testRule()
	okRule.ID = 1
	busyRule := testRule()
	busyRule.ID = 2
	busyRule.Name = "busy"
	corruptRule := testRule()
	corruptRule.ID = 3
	corruptRule.Name = "corrupt"

	store := &fakeProbeRuleStore{
		rules:   []domain.ProbeRule{okRule, busyRule, corruptRule},
		corrupt: map[int64]bool{corruptRule.ID: true},
		lockOK:  true,
		lockBusy: map[int64]bool{
			// busyRule 的锁被别的实例占着 ⇒ lock_missed。
			busyRule.ID: true,
		},
		due:            []repository.DueRow{dueRow(5, false)},
		refreshDeleted: 3,
		states:         []domain.ProbeRuleState{{RuleID: corruptRule.ID, AccountID: 6, IdentityRevision: 9}},
	}
	prober := &fakeRuleProber{results: map[int64]domain.ProbeResult{
		5: {Success: true, OutputPreview: "21"},
	}}
	// 让 busyRule 之前的那条「预算/单飞/本地不可用」三类也各记一次：改用一条
	// 额外规则做不到（它要有锁），因此在 okRule 的批里塞三种结果。
	store.due = []repository.DueRow{dueRow(5, false), dueRow(6, false), dueRow(7, false), dueRow(8, false)}
	prober.errs = map[int64]error{
		6: errProbeSkipBudget,
		7: errProbeSkipFlight,
		8: fmt.Errorf("%w: account 8 missing", errProbeLocalUnusable),
	}

	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	got := prober.stats.snapshot()
	require.Equal(t, ProbeRuleRunnerStats{
		Probed:              1,
		SkippedBudget:       1,
		SkippedFlight:       1,
		LockMissed:          1,
		LocalUnusable:       1,
		TargetsCorrupt:      1,
		ConditionsRefreshed: 1,
		ConditionsDeleted:   3,
	}, got, "八计数的口径必须与契约的字段清单一致")

	// runner 的 Stats() 必须是同一份计数（/ops/workers 的唯一数据源）。
	r := &ProbeRuleRunner{w: w}
	require.Equal(t, got, r.Stats(), "ProbeRuleRunner.Stats 必须直出同一份快照")
}

// TestListErrorDoesNothing：规则列表读不出来 ⇒ 本 tick 什么都不做（不推进、
// 不写行）。我们连「哪些账号该到期」都不知道。
func TestListErrorDoesNothing(t *testing.T) {
	store := &fakeProbeRuleStore{listErr: errors.New("db down")}
	w := newProbeRuleWorker(store, &fakeRuleProber{})
	w.Tick(context.Background())

	saved, advanceCalls, _ := store.snap()
	require.Empty(t, saved)
	require.Zero(t, advanceCalls)
	require.Zero(t, store.lockCalls, "连锁都不该抢")
}

// TestWorkerNilSafe：未装配的 worker 不 panic（Tick/Run 都是 no-op）。
func TestWorkerNilSafe(t *testing.T) {
	var w *probeRuleWorker
	w.Tick(context.Background())

	empty := &probeRuleWorker{store: nil, prober: nil}
	empty.Tick(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	empty.Run(ctx) // 已取消的 ctx ⇒ 立即返回
}

// TestProbeRuleRunnerStartActuallyTicks 是 C1 的**行为锚点**。
//
// 背景：实现阶段 worker 从未被组合根构造（只被本文件的测试直接 new），
// 结果规则巡检永不运行且无任何报错。结构断言能抓住"漏接线"，
// 但如果 ProbeRuleRunner.Start 只是返回 nil 而不起协程，结构断言仍然会绿。
// 所以这里钉住真实行为：Start 之后**必须**有 tick 发生。
//
// 用 channel 屏障替代 sleep 轮询（仓库红线 9）：store 在每次 AcquireRuleTickLock
// 非阻塞投递一次，测试阻塞等它 —— 「等到」即证 tick 真的跑过。
func TestProbeRuleRunnerStartActuallyTicks(t *testing.T) {
	store := &fakeProbeRuleStore{
		lockOK: true,
		lockCh: make(chan struct{}, 1),
		// Tick 会先列规则；**没有规则就不会走到加锁**，所以必须给一条。
		rules: []domain.ProbeRule{testRule()},
	}
	r := NewProbeRuleRunner(store, &fakeRuleProber{})
	require.NotNil(t, r)

	// 把 tick 调快，避免测试等 30s（首 tick 仍需等满一个周期）。
	r.w.tick = time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, r.Start(ctx), "Start 不得报错")

	select {
	case <-store.lockCh: // tick 真的发生了一次
	case <-time.After(2 * time.Second):
		t.Fatal("Start 之后没有任何 tick（AcquireRuleTickLock 从未被调用）——巡检不会运行")
	}

	require.NoError(t, r.Close(ctx), "Close 必须成功（不排空）")
	require.Equal(t, "probeRules", r.Name(), "管理面名字必须稳定（注册序与 /ops/workers 依赖）")
}

// TestRunStopsOnContextCancel：Run 必须在 ctx 取消后返回（不泄漏 goroutine）。
func TestRunStopsOnContextCancel(t *testing.T) {
	store := &fakeProbeRuleStore{
		lockOK: true,
		lockCh: make(chan struct{}, 1),
		rules:  []domain.ProbeRule{testRule()}, // 无规则则 Tick 不会走到加锁
	}
	w := newProbeRuleWorker(store, &fakeRuleProber{})
	w.tick = time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()

	// 屏障替代 sleep（仓库红线 9）：等「至少一个 tick 真的跑过」证明 Run 已进入
	// 循环并阻塞在 select 上，再取消。
	select {
	case <-store.lockCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Run 未跑出任何 tick")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run 未在 ctx 取消后返回（goroutine 泄漏）")
	}
}

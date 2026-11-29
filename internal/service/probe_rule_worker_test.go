// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_worker_test.go 钉住 worker 的三条语义（spec §8.3）：
//
//	TestRuleBusyIsSkipNotFail            忙 ⇒ 零状态行写入（不产生 ProbeResult）
//	TestLockBusyDoesNotAdvanceNextDue   锁失败 ⇒ 零状态行、零 AdvanceDueBulk
//	TestSkipAdvancesNextDue             预算/单飞跳过 ⇒ 恰好一次批量推进
//
// 用记账 fake 而不是真库：这里要断言的是「调了几次、参数是什么」，「零调用」这类
// 断言在 fake 上是精确的。

import (
	"context"
	"errors"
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

	rules     []domain.ProbeRule
	listErr   error
	due       []repository.DueRow
	dueErr    error
	lockOK    bool
	lockErr   error
	lockCalls int

	saved        []domain.ProbeRuleState
	saveErr      error
	advanced     [][]repository.AdvanceDue
	advanceCalls int

	// captured 记录 DueAndMissing 收到的作用域（钉住 §3.2「必须带 owner scope」）。
	capturedScope domain.AccountScope
	capturedLimit int
	capturedRev   int64
	// capturedGroup 记录 DueAndMissing 收到的分组（§9.1 三态：nil = 不过滤）。
	// dueCalls 计数它被调用的次数：跳过语义只能靠「根本没调用」区分。
	capturedGroup *int64
	dueCalls      int
	// groupCalls 记录 GetGroup 收到的 id（nil = 一次都没调）；groupErrs 按 id
	// 注入错误（nil = 该 id 不存在，返回 repository.ErrNotFound）。
	groupCalls []int64
	groups     map[int64]domain.Group
	groupErr   error

	// lockCh 在每次 AcquireRuleTickLock 被调用时**非阻塞**投递一次（容量 1，
	// 只关心「至少发生过一次」）。用 channel 屏障替代 sleep 轮询（仓库红线 9）。
	lockCh chan struct{}
}

func (f *fakeProbeRuleStore) ListEnabledProbeRules(context.Context) ([]domain.ProbeRule, error) {
	return f.rules, f.listErr
}

// GetGroup 只认 groups 里显式登记的 id；其余一律 repository.ErrNotFound
// （与真 repo 的 errMissingID 同形）。groupErr 用于注入 DB 故障。
func (f *fakeProbeRuleStore) GetGroup(_ context.Context, id int64) (*domain.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupCalls = append(f.groupCalls, id)
	if f.groupErr != nil {
		return nil, f.groupErr
	}
	g, ok := f.groups[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	return &g, nil
}

func (f *fakeProbeRuleStore) DueAndMissing(_ context.Context, _ int64, ruleRevision int64, groupID *int64,
	ownerScope domain.AccountScope, _ time.Time, limit int) ([]repository.DueRow, error) {
	f.mu.Lock()
	f.capturedScope = ownerScope
	f.capturedLimit = limit
	f.capturedRev = ruleRevision
	f.capturedGroup = groupID
	f.dueCalls++
	f.mu.Unlock()
	return f.due, f.dueErr
}

// snapGroup 返回 DueAndMissing 收到的分组（非 nil 时拷贝值）与调用次数。
func (f *fakeProbeRuleStore) snapGroup() (*int64, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var g *int64
	if f.capturedGroup != nil {
		v := *f.capturedGroup
		g = &v
	}
	return g, f.dueCalls
}

// snapGroupCalls 返回 GetGroup 收到的 id 序列。
func (f *fakeProbeRuleStore) snapGroupCalls() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.groupCalls...)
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

func (f *fakeProbeRuleStore) AcquireRuleTickLock(context.Context, int64) (func(), bool, error) {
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
	if !f.lockOK {
		return nil, false, nil
	}
	return func() {}, true, nil
}

func (f *fakeProbeRuleStore) snap() (saved []domain.ProbeRuleState, advanceCalls int, advanced [][]repository.AdvanceDue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.ProbeRuleState(nil), f.saved...), f.advanceCalls,
		append([][]repository.AdvanceDue(nil), f.advanced...)
}

// fakeRuleProber 按 accountID 返回预设结果。
type fakeRuleProber struct {
	mu sync.Mutex
	// results 键 = accountID；缺失 = 该账号返回 err（默认是 skip）。
	results map[int64]domain.ProbeResult
	errs    map[int64]error
	calls   []int64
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
		return nil, errProbeSkip
	}
	return &res, nil
}

func (f *fakeRuleProber) called() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.calls...)
}

// testRule 是一条普通的启用规则。
func testRule() domain.ProbeRule {
	return domain.ProbeRule{
		ID: 11, OwnerUID: 0, Name: "r", Model: "m", Prompt: "answer 21",
		ExpectRegex: `^21$`, IntervalS: 60, Enabled: true, Revision: 3,
	}
}

// dueRow 构造一行 DueRow（带一个旧结论或不带）。
func dueRow(accountID int64, withState bool) repository.DueRow {
	row := repository.DueRow{AccountID: accountID, IdentityRevision: 7, RuleRevision: 3}
	if withState {
		row.Outcome = domain.ProbeOutcomePass
		row.NextDueAt = time.Unix(0, 0)
	}
	return row
}

// TestRuleBusyIsSkipNotFail 是「忙是 skip 不是 fail」的锚点（spec §8.3）：
// ProbeAccountForRule 返回 errProbeSkip 时**零状态行写入**。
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
	// 两个账号都「忙」（fake 的默认行为就是返回 errProbeSkip）。
	prober := &fakeRuleProber{}

	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	saved, advanceCalls, _ := store.snap()
	require.Empty(t, saved, "跳过**不得**写任何状态行（忙不是 fail）")
	require.Equal(t, []int64{1, 2}, prober.called(), "两个账号都被尝试过")
	require.Equal(t, 1, advanceCalls, "跳过必须推进 next_due_at——**恰好一次批量调用**，不是 N 次")
}

// TestLockBusyDoesNotAdvanceNextDue：AcquireRuleTickLock 返回 ok=false ⇒
// **零**状态行写入、**零** AdvanceDueBulk 调用。
//
// 与 skip 的语义**相反**：别的实例正在跑这条规则，它自己的 SaveState 会推进。
// 两个实例都推 = 时间被推两次。
func TestLockBusyDoesNotAdvanceNextDue(t *testing.T) {
	rule := testRule()
	store := &fakeProbeRuleStore{
		rules:  []domain.ProbeRule{rule},
		lockOK: false, // 另一个实例持锁
		due:    []repository.DueRow{dueRow(1, true)},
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
	prober := &fakeRuleProber{} // 全部跳过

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
}

// TestSaveStateOnRealProbe：真探过的才写状态格，且 next_due_at 带 jitter。
func TestSaveStateOnRealProbe(t *testing.T) {
	rule := testRule()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeProbeRuleStore{
		rules:  []domain.ProbeRule{rule},
		lockOK: true,
		due:    []repository.DueRow{dueRow(1, false)},
	}
	prober := &fakeRuleProber{results: map[int64]domain.ProbeResult{
		1: {Success: true, OutputPreview: "21"},
	}}

	w := newProbeRuleWorker(store, prober)
	w.now = func() time.Time { return now }
	w.Tick(context.Background())

	saved, advanceCalls, _ := store.snap()
	require.Len(t, saved, 1)
	require.Zero(t, advanceCalls, "真探过的不进 skipped 批量")
	require.Equal(t, domain.ProbeOutcomePass, saved[0].Outcome)
	require.Equal(t, int64(1), saved[0].AccountID)
	require.Equal(t, int64(7), saved[0].IdentityRevision)
	require.Equal(t, int64(3), saved[0].RuleRevision)
	require.Equal(t, now, saved[0].ObservedAt)

	// next_due_at = now + interval + jitter（jitter 可正可负）。
	wantBase := now.Add(60 * time.Second)
	delta := saved[0].NextDueAt.Sub(wantBase)
	require.LessOrEqual(t, delta.Abs(), 30*time.Second,
		"next_due_at 必须落在 now+interval±span 内（span 至少一个 tick）")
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
	require.Len(t, saved, 1, "答错是结论，必须落状态行")
	require.Equal(t, domain.ProbeOutcomeFail, saved[0].Outcome)
	require.Empty(t, saved[0].Reason)
	require.Equal(t, 1, saved[0].ConsecutiveAnswerFailures)
}

// TestRealErrorAlsoAdvancedNotJudged：真错（账号缺失等）只推进到期时刻，
// **不写判定列**——这不是探测结论，不该污染降智计数。
func TestRealErrorAlsoAdvancedNotJudged(t *testing.T) {
	store := &fakeProbeRuleStore{
		rules:  []domain.ProbeRule{testRule()},
		lockOK: true,
		due:    []repository.DueRow{dueRow(1, false)},
	}
	prober := &fakeRuleProber{errs: map[int64]error{
		1: errors.New("service: account 1 has no template"),
	}}
	w := newProbeRuleWorker(store, prober)
	w.Tick(context.Background())

	saved, advanceCalls, advanced := store.snap()
	require.Empty(t, saved, "真错不写判定列")
	require.Equal(t, 1, advanceCalls)
	require.Len(t, advanced[0], 1)
}

// TestDueAndMissingCarriesRuleOwnerScope：worker 必须按**规则行**的 owner 物化
// 账号集合（§3.2 禁止 context.Background() 现算）。
func TestDueAndMissingCarriesRuleOwnerScope(t *testing.T) {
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
			store := &fakeProbeRuleStore{rules: []domain.ProbeRule{rule}, lockOK: true}
			w := newProbeRuleWorker(store, &fakeRuleProber{})
			w.Tick(context.Background())

			require.Equal(t, tc.wantSet, store.capturedScope.Set,
				"作用域必须来自规则 owner_uid（不是 tick 的 ctx）")
			require.Equal(t, tc.wantUID, store.capturedScope.OwnerUID)
			require.Equal(t, maxAccountsPerTickPerRule, store.capturedLimit,
				"批大小上限必须由 worker 显式传递")
			require.Equal(t, rule.Revision, store.capturedRev,
				"revision 必须是规则的当前 revision（fencing）")
		})
	}
}

// TestWorkerResolvesRuleGroupLiveness 是 **I-1 的行为锚点**（spec §9.1）。
//
// 缺陷：规则绑定的分组被**软删**后，界面显示「全部账号」（ListGroups 过滤
// deleted_at ⇒ 下拉里没有这个组），实际却只探该组账号（probe_rules.group_id
// 仍指着它）。硬删由 FK ON DELETE SET NULL 退化为全部账号，软删不触发外键 ⇒
// 同一个业务事件（「这个分组不再存在」）在两条路径上语义不一致。
//
// 判据全部落在 DueAndMissing **实际收到什么**：
//
//	存活分组    ⇒ 收到 &id（仍然只探该组）
//	已软删分组  ⇒ 收到 nil（退化为全部账号，与硬删一致）
//	分组不存在  ⇒ 收到 nil（同上）
//	group_id=0  ⇒ 收到 nil 且**照常调用**（防御性分支：0 无法入库——
//	              probe_rules.group_id 是 groups(id) 外键，groups.id 从 1 起；
//	              写入面也把 0 归一成 NULL）
//	GetGroup 报错 ⇒ **根本没调用** DueAndMissing（跳过，不扩大探测范围）
//
// 变异判别力：把 resolveProbeRuleGroupID 换回裸传 rule.GroupID ⇒ 「已软删」「不存在」
// 两条子用例红（收到 &id 而不是 nil），「group_id=0」那条保持绿（它本就传 &0 ⇒
// 归一后仍是 nil）——这正是「三态不能合并」的证据。
func TestWorkerResolvesRuleGroupLiveness(t *testing.T) {
	liveID := int64(42)
	goneID := int64(43)
	zeroID := int64(0)
	brokenID := int64(44)
	deletedAt := time.Now()

	// newStore 造一个「锁能抢到 + 有一个候选账号」的 store，规则绑定 groupID。
	newStore := func(groupID *int64, groups map[int64]domain.Group, groupErr error) *fakeProbeRuleStore {
		rule := testRule()
		rule.GroupID = groupID
		return &fakeProbeRuleStore{
			rules:    []domain.ProbeRule{rule},
			lockOK:   true,
			due:      []repository.DueRow{dueRow(1, false)},
			groups:   groups,
			groupErr: groupErr,
		}
	}

	t.Run("存活分组 ⇒ 仍传该组 id", func(t *testing.T) {
		store := newStore(&liveID, map[int64]domain.Group{liveID: {ID: liveID}}, nil)
		w := newProbeRuleWorker(store, &fakeRuleProber{})
		w.Tick(context.Background())

		got, _ := store.snapGroup()
		require.NotNil(t, got, "存活分组必须仍然过滤——否则规则会悄悄扩大到全部账号")
		require.Equal(t, liveID, *got)
		require.Equal(t, []int64{liveID}, store.snapGroupCalls(), "存活与否必须查库确认")
	})

	t.Run("已软删分组 ⇒ 退化为全部账号（传 nil）", func(t *testing.T) {
		store := newStore(&goneID, map[int64]domain.Group{
			goneID: {ID: goneID, DeletedAt: &deletedAt},
		}, nil)
		w := newProbeRuleWorker(store, &fakeRuleProber{})
		w.Tick(context.Background())

		got, dueCalls := store.snapGroup()
		require.Nil(t, got,
			"软删与硬删是同一业务事件：分组不再存活 ⇒ 规则作用于该 owner 名下全部账号"+
				"（spec §9.1）。拿到 &id 意味着界面说「全部账号」而实际只探该组")
		require.Equal(t, 1, dueCalls, "退化是**照常探测**（范围变宽），不是跳过")
	})

	t.Run("分组不存在 ⇒ 退化为全部账号（传 nil）", func(t *testing.T) {
		// groups 为空 ⇒ GetGroup 返回 repository.ErrNotFound（真 repo 同形）。
		store := newStore(&goneID, nil, nil)
		w := newProbeRuleWorker(store, &fakeRuleProber{})
		w.Tick(context.Background())

		got, dueCalls := store.snapGroup()
		require.Nil(t, got, "分组行已不存在（硬删未及/数据损坏）⇒ 与软删同语义：全部账号")
		require.Equal(t, 1, dueCalls, "同上：退化是照常探测")
	})

	t.Run("group_id=0（不可能入库，防御性分支）⇒ 传 nil 且照常调用", func(t *testing.T) {
		store := newStore(&zeroID, nil, nil)
		w := newProbeRuleWorker(store, &fakeRuleProber{})
		w.Tick(context.Background())

		got, dueCalls := store.snapGroup()
		require.Equal(t, 1, dueCalls,
			"「未分组」必须**照常探测**：DueAndMissing 的 =0 分支是 NOT EXISTS（不在任何组里），"+
				"把 0 当成「跳过」会让这条规则永远不探测")
		require.Nil(t, got,
			"传的是解析结果：0 在这里被归一成 nil（= 该 owner 名下全部账号）。"+
				"注意 0 在**存储面不可能存在**（probe_rules.group_id 是 groups(id) 外键，"+
				"groups.id 从 1 起；写入面也把 0 归一成 NULL），所以本用例钉的是防御性分支，"+
				"不是一条真实的规则形态；把它改成 return rule.GroupID 会让 0 落到"+
				"NOT EXISTS 分支 = 探 0 个账号 = 静默停摆")
		require.Empty(t, store.snapGroupCalls(),
			"**不得**对 0 调 GetGroup：GetGroup(0) 必然 ErrNotFound，"+
				"会把它误判成「分组读失败」而跳过整条规则")
	})

	t.Run("GetGroup 读失败 ⇒ 本 tick 跳过该规则", func(t *testing.T) {
		store := newStore(&brokenID, nil, errors.New("db down"))
		w := newProbeRuleWorker(store, &fakeRuleProber{})
		w.Tick(context.Background())

		require.Equal(t, []int64{brokenID}, store.snapGroupCalls(),
			"必须真的查过分组才谈得上「读失败」——否则跳过可能是锁/C1 等其它分支造成的假绿")

		_, dueCalls := store.snapGroup()
		require.Zero(t, dueCalls,
			"分组存活状态读不出来 ⇒ **不能**猜它是「全部账号」：一次读库抖动就把只探某分组的"+
				"规则扩大到该 owner 名下全部账号（越权探测 + 成本放大）。本 tick 跳过，下个 tick 重试")

		saved, advanceCalls, _ := store.snap()
		require.Empty(t, saved, "跳过 ⇒ 零状态行写入（我们不探测就不下结论）")
		require.Zero(t, advanceCalls, "跳过 ⇒ 不推进 next_due_at（不假装探过）")
	})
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
// 用 channel/轮询替代 sleep：lockCalls 是 store 上的计数，等到它 > 0 即证 tick 跑过。
// 用 channel 屏障替代 sleep 轮询（仓库红线 9）：store 在每次 AcquireRuleTickLock
// 非阻塞投递一次，测试阻塞等它 —— 「等到」即证 tick 真的跑过。
func TestProbeRuleRunnerStartActuallyTicks(t *testing.T) {
	store := &fakeProbeRuleStore{
		lockOK: true,
		lockCh: make(chan struct{}, 1),
		// Tick 会先列规则；**没有规则就不会走到加锁**，所以必须给一条。
		// （这次失败恰好证明屏障是真的在看行为，而不是恒绿。）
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
	// 循环并阻塞在 select 上，再取消。原来的 sleep(10ms) 是把「调度器是否已经跑到
	// 那行」赌在时钟上——本来就该用事件等。
	// 注意 fake 必须带一条 rule，否则 Tick 不会走到加锁（见上面那条用例的教训）。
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

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_worker.go 是探测规则的后台巡检（spec probe-conditions §5.2/§5.3/§7）。
//
// 每次 tick、每条启用规则：
//
//	抢规则的跨实例锁（C4）
//	  → targets / labels 解析失败？整条跳过 + targets_corrupt / labels_corrupt + 推进它的历史命中集到期
//	  → 一次 DueAndMissing 取候选（选择器三维 AND/OR；含从未探测过的账号，B1）
//	  → 逐个账号跑 ProbeAccountForRule（内部两道准入 C2/C1）
//	  → 真探过的写状态格（domain.Observe 是唯一判定）；被跳过的一次批量推进 next_due_at
//	  → 批末对本 tick 真探过的账号重算账号级条件投影
//	  → 放锁
//
// 三件容易做错的事，这里各有一个明确位置：
//
//  1. 「锁失败」与「预算不足」**语义相反**，绝不合并成一个分支：
//     锁失败 ⇒ 本 tick 完全不碰这条规则（别的实例在跑，它会推进 next_due_at）
//     预算不足 ⇒ **必须**推进 next_due_at（否则同账号每 tick 重试，永久饥饿）
//  2. 跳过推进必须**一次批量 UPDATE**，不在循环里逐条写。
//  3. targets / labels 脏值 **fail-closed**：绝不当成空值（空 targets = 该 owner 全部
//     账号，那正是 U2 要消灭的 fail-open；空 labels 则是「这条规则不打任何 label」）。
//     它们由 ProbeRuleRow.TargetsErr / LabelsErr 逐条携带，只影响这一条规则，并各自
//     有自己的计数（合并计数会让运维读到混成因的数字）。

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// maxAccountsPerTickPerRule 是**单 tick 单规则的批大小上限**（不是并发限制）。
//
// 理由不是并发，而是 per-rule advisory lock 的**持有期**与批量 UPDATE 的规模：
// 锁要跨整个循环持有，批越大锁越久（256 × 平均 2s ≈ 9 分钟）。
//
// ⚠ 这不是成本机制。最坏情况下 256 个账号各跑到 ProbeTimeout（120s）会把锁持有
// 约 8.5 小时——那是明确接受的代价（spec §3.4 的「诚实算术」）：影响面仅限这一条
// 规则（别的规则有自己的锁键），影响的是新鲜度而非正确性。调批大小治不了「每个
// 都超时」这个病。
const maxAccountsPerTickPerRule = 256

// probeRuleStore 是 worker 需要的持久面（窄接口，由 *repository.Repository 满足）。
//
// 抽成接口而不是直接依赖具体的 repo 类型：worker 的单测要断言「锁忙时零状态行
// 写入」，用一个记账 fake 比造真库简单得多，而且「零调用」这类断言在 fake 上
// 是精确的。
type probeRuleStore interface {
	// ListEnabledProbeRules 逐条携带 targets 解析错误（脏值只跳过那一条规则）。
	ListEnabledProbeRules(ctx context.Context) ([]repository.ProbeRuleRow, error)
	// DueAndMissing 候选集由**目标选择器**决定（三维 AND/OR，空 = 该 owner 全部）。
	DueAndMissing(ctx context.Context, ruleID, ruleRevision int64, targets domain.ProbeTargets,
		ownerScope domain.AccountScope, now time.Time, limit int) ([]repository.DueRow, error)
	SaveState(ctx context.Context, state domain.ProbeRuleState) error
	AdvanceDueBulk(ctx context.Context, rows []repository.AdvanceDue) (int64, error)
	AcquireRuleTickLock(ctx context.Context, ruleID int64) (release func(), ok bool, err error)
	// ListProbeRuleStates 只用于脏规则那条路径：把它的**历史命中集**到期推进
	// （见 advanceCorruptRuleDue）。
	ListProbeRuleStates(ctx context.Context, q repository.ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error)
	// RefreshProbeConditions 批末重算账号级条件投影（唯一聚合语句）。
	RefreshProbeConditions(ctx context.Context, accountIDs []int64) (int64, error)
}

// ruleProber 是 worker 需要的探测面（Service 满足它）。
//
// 只暴露 ProbeAccountForRule —— worker 因此**结构上不可能**调 ProbeAccount
// （人工测试路径，带 probe busy 语义）或原文通道。
//
// probeRuleCounters 让 worker 与 Service（请求路径上的条件重算）共用**同一份**
// 计数器：/ops/workers 读的是 ProbeRuleRunner，而「刷新」有一半发生在请求路径上。
type ruleProber interface {
	ProbeAccountForRule(ctx context.Context, rule domain.ProbeRule, accountID int64) (*domain.ProbeResult, error)
	probeRuleCounters() *probeRuleStats
}

// probeRuleStats 是规则巡检的九计数（spec probe-labels-picker §7；全部原子计数，零锁快照）。
//
// 口径：
//   - probed 只统计 SaveState **成功**的行（跳过/失败行不计数，也不推进 probed_at）；
//   - skipped_budget / skipped_flight 是两个**不同**资源原因（字节预算 / 账号单飞）；
//   - lock_missed 是跨实例锁被占（本 tick 完全不碰该规则）；
//   - local_unusable 是「规则 × 账号」本地不可用（账号已删/模型不适用/凭据缺失）；
//   - targets_corrupt / labels_corrupt 是两个**不同脏值**导致的整条跳过。两者必须是
//     独立的计数位（spec §7 / 评审 I4）：复用一个位会让运维读到的数字混两种成因，
//     而它们的处置（改选择器 vs 改 label 声明）完全不同；
//   - conditions_refreshed 是重算成功覆盖的账号数，conditions_deleted 是重算删掉的
//     条件行数（「已无 fresh 观测」）。
type probeRuleStats struct {
	probed              atomic.Int64
	skippedBudget       atomic.Int64
	skippedFlight       atomic.Int64
	lockMissed          atomic.Int64
	localUnusable       atomic.Int64
	targetsCorrupt      atomic.Int64
	labelsCorrupt       atomic.Int64
	conditionsRefreshed atomic.Int64
	conditionsDeleted   atomic.Int64
}

// ProbeRuleRunnerStats 是 /ops/workers 的 probeRules 段（字段清单同步义务见
// openapi WorkerStatus.stats 的 description）。
type ProbeRuleRunnerStats struct {
	Probed              int64 `json:"probed"`
	SkippedBudget       int64 `json:"skipped_budget"`
	SkippedFlight       int64 `json:"skipped_flight"`
	LockMissed          int64 `json:"lock_missed"`
	LocalUnusable       int64 `json:"local_unusable"`
	TargetsCorrupt      int64 `json:"targets_corrupt"`
	LabelsCorrupt       int64 `json:"labels_corrupt"`
	ConditionsRefreshed int64 `json:"conditions_refreshed"`
	ConditionsDeleted   int64 `json:"conditions_deleted"`
}

// snapshot 是原子读组装（O(1)、零锁）。
func (s *probeRuleStats) snapshot() ProbeRuleRunnerStats {
	if s == nil {
		return ProbeRuleRunnerStats{}
	}
	return ProbeRuleRunnerStats{
		Probed:              s.probed.Load(),
		SkippedBudget:       s.skippedBudget.Load(),
		SkippedFlight:       s.skippedFlight.Load(),
		LockMissed:          s.lockMissed.Load(),
		LocalUnusable:       s.localUnusable.Load(),
		TargetsCorrupt:      s.targetsCorrupt.Load(),
		LabelsCorrupt:       s.labelsCorrupt.Load(),
		ConditionsRefreshed: s.conditionsRefreshed.Load(),
		ConditionsDeleted:   s.conditionsDeleted.Load(),
	}
}

// probeRuleWorker 是规则巡检的执行体。
type probeRuleWorker struct {
	store  probeRuleStore
	prober ruleProber
	// stats 与 Service 共享同一份计数器（请求路径上的条件重算也往里加）。
	stats *probeRuleStats
	// now / tick 是可注入的时钟与周期（测试用；生产是 time.Now / tickPeriod）。
	//
	// 刻意**没有** logger 字段：每次探测的日志已经由 Service.logProbe 记录一次
	// 固定分类（spec §7：字段表不增加任何字段）。worker 再记一条只会多出一个
	// 可能泄露 prompt 的位置，没有任何收益。
	now  func() time.Time
	tick time.Duration
}

// newProbeRuleWorker 装配 worker。
func newProbeRuleWorker(store probeRuleStore, prober ruleProber) *probeRuleWorker {
	stats := prober.probeRuleCounters()
	if stats == nil {
		// 替身 prober 可以不共享计数器；此时 worker 自带一份（生产恒共享与
		// Service 同一份，因为请求路径上的条件重算也往里加）。
		stats = &probeRuleStats{}
	}
	return &probeRuleWorker{
		store:  store,
		prober: prober,
		stats:  stats,
		now:    time.Now,
		tick:   tickPeriod,
	}
}

// Tick 跑一轮：列规则 → 逐规则加锁 → 跑批。
//
// 导出给装配点与测试调用（生产由 Run 的循环驱动）。
func (w *probeRuleWorker) Tick(ctx context.Context) {
	if w == nil || w.store == nil || w.prober == nil {
		return
	}
	now := w.now()
	rows, err := w.store.ListEnabledProbeRules(ctx)
	if err != nil {
		// 规则列表读不出来（DB 故障）：本 tick 什么都不做。不推进任何 next_due_at
		// ——我们连「哪些账号该到期」都不知道。
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if row.TargetsErr != nil {
			// 脏 targets：整条规则跳过（其它规则照跑）。**绝不当空选择器**——
			// 空选择器的语义是「该 owner 名下全部账号」。
			w.stats.targetsCorrupt.Add(1)
			w.advanceCorruptRuleDue(ctx, row)
			continue
		}
		if row.LabelsErr != nil {
			// 脏 labels：同样整条跳过。为什么不「当成没有 label 继续探」——探测结果会
			// 被写成状态行，而该规则的 label 声明不可读意味着**读面无法解释这一行**
			// （它的 label 集合是不确定的）。与 targets 同一条 fail-closed 纪律，但计数
			// 独立：两种脏值的处置完全不同（改选择器 vs 改 label 声明）。
			w.stats.labelsCorrupt.Add(1)
			w.advanceCorruptRuleDue(ctx, row)
			continue
		}
		w.runRule(ctx, row.Rule, now)
	}
}

// advanceCorruptRuleDue 把一条脏规则（targets 或 labels 不可读）的**历史命中集**到期
// 推进一个 tick。
//
// 为什么需要它：脏规则本 tick 一个账号都探不了，若什么都不做，它历史命中集里的
// 账号会一直停在「已到期」。推进不改变任何判定（只写 next_due_at/observed_at，
// 不写 probed_at），语义是诚实的：「这一轮我们没探它们」。账号集合取历史命中集
// 而不是当前目标集——脏值意味着**没有**可用的目标集，而历史命中集是可读的事实。
// labels 脏值复用同一条路径：它同样让整条规则本 tick 一个账号都探不了。
//
// 上限沿用 maxAccountsPerTickPerRule：脏规则的推进不该比正常规则的一批更重；
// 超过的部分下个 tick 继续推进（幂等，无饥饿）。
func (w *probeRuleWorker) advanceCorruptRuleDue(ctx context.Context, row repository.ProbeRuleRow) {
	rule := row.Rule
	now := w.now()
	states, _, err := w.store.ListProbeRuleStates(ctx, repository.ProbeRuleStateQuery{
		RuleID: rule.ID,
		Limit:  maxAccountsPerTickPerRule,
	})
	if err != nil || len(states) == 0 {
		return
	}
	rows := make([]repository.AdvanceDue, 0, len(states))
	for _, state := range states {
		rows = append(rows, repository.AdvanceDue{
			RuleID:           rule.ID,
			AccountID:        state.AccountID,
			RuleRevision:     rule.Revision,
			IdentityRevision: state.IdentityRevision,
			NextDue:          now.Add(w.tick),
			Observed:         now,
		})
	}
	_, _ = w.store.AdvanceDueBulk(ctx, rows)
}

// runRule 跑一条规则的一个 tick。
func (w *probeRuleWorker) runRule(ctx context.Context, rule domain.ProbeRule, now time.Time) {
	// C4：跨实例互斥，粒度 = 规则，持有到本规则这批跑完。
	release, ok, err := w.store.AcquireRuleTickLock(ctx, rule.ID)
	if err != nil {
		// 锁拿不到（DB 故障/未装配池）：本 tick 不碰这条规则。**不推进** next_due_at。
		return
	}
	if !ok {
		// 别的实例正在跑这条规则：本 tick 完全不碰它（不推进 next_due_at——
		// 否则两个实例会把时间推两次）。这是**可观测**的资源事实，计数。
		w.stats.lockMissed.Add(1)
		return
	}
	defer release()
	w.runRuleBatch(ctx, rule, now)
}

// runRuleBatch 是本 tick 的实际执行：取候选 → 逐个探测 → 批量推进跳过项 → 批末重算条件。
func (w *probeRuleWorker) runRuleBatch(ctx context.Context, rule domain.ProbeRule, now time.Time) {
	// 账号集合必须**带 owner scope 物化**（§3.2）：不能拿 context.Background()
	// 现算——AccountScopeFrom(background) 返回 {Set:false} ⇒ 全量放行。
	//
	// 规则的 owner_uid 决定作用域：0 = 平台规则（管理面全量），>0 = 供应商面。
	// 选择器（rule.Targets）已在此前的 Tick 里确认可解析（脏值走另一条路径），
	// 因此这里不再有「分组存活解析」这一层：引用不匹配只是不命中（fail-closed）。
	due, err := w.store.DueAndMissing(ctx, rule.ID, rule.Revision, rule.Targets,
		ruleAccountScope(rule.OwnerUID), now, maxAccountsPerTickPerRule)
	if err != nil {
		return
	}
	if len(due) == 0 {
		return
	}

	// skipped 收集「本轮没探成」的行，最后**一次**批量推进（§3.7 ②）。
	skipped := make([]repository.AdvanceDue, 0, len(due))
	// probedAccounts 是本 tick **真探过并写成状态行**的账号：只有它们参与批末的
	// 条件重算（跳过的账号没有任何新观测，重算它们只会白发一条语句）。
	probedAccounts := make([]int64, 0, len(due))

	for _, row := range due {
		if ctx.Err() != nil {
			return
		}
		res, perr := w.prober.ProbeAccountForRule(ctx, rule, row.AccountID)
		switch {
		case perr != nil && probeRuleSkipError(perr):
			// 「忙」是 skip：不写判定列，只把 next_due_at 推后一个 tick。
			// **这是饥饿环唯一的解药**：跳过若不推进，该账号下一 tick 依然到期，
			// 永远排在固定子集后面。两种资源原因分开计数（预算 vs 单飞）。
			if isProbeSkipBudget(perr) {
				w.stats.skippedBudget.Add(1)
			} else {
				w.stats.skippedFlight.Add(1)
			}
			skipped = append(skipped, w.skipRow(rule, row, now))
			continue
		case perr != nil && isProbeLocalUnusable(perr):
			// 本地不可用（账号已删/模型不适用于模板/凭据缺失）：确定性事实，
			// 单独计数——它与「资源不够」在运维面是两条完全不同的处置路径。
			// 同样只推进到期、不写判定列。
			w.stats.localUnusable.Add(1)
			skipped = append(skipped, w.skipRow(rule, row, now))
			continue
		case perr != nil:
			// 其它真错（DB 故障等）：同样只推进到期时刻，不写判定列——这不是
			// 探测结论，不该污染降智计数。
			skipped = append(skipped, w.skipRow(rule, row, now))
			continue
		case res == nil:
			// 防御：探测面返回 (nil, nil) 是装配错误。按真错处理。
			skipped = append(skipped, w.skipRow(rule, row, now))
			continue
		}

		// 真探过了：唯一判定实现 + 写状态格（七个事实列 + 两计数）。`outcome`/`reason`
		// 那两列「兼容镜像」已随 `0011_probe_legacy_contract` 从库里删除（`SaveState`
		// 不再写它们，也不再有任何镜像列需要保持同步）。
		obs := domain.Observe(rule, *res, row.PrevState(rule.ID))
		nextDue := now.Add(time.Duration(rule.IntervalS+jitterSeconds(rule.ID, row.AccountID, rule.IntervalS)) * time.Second)
		probedAt := now
		state := domain.ProbeRuleState{
			RuleID:           rule.ID,
			AccountID:        row.AccountID,
			IdentityRevision: row.IdentityRevision,
			RuleRevision:     rule.Revision,
			NextDueAt:        nextDue,
			ObservedAt:       now,
			// probed_at 只有真探测才写（跳过路径保持原值，见 §4.3）。
			ProbedAt: &probedAt,
		}
		obs.ApplyTo(&state)
		if err := w.store.SaveState(ctx, state); err != nil {
			// 写入失败：不重试（下一 tick 会重新选中它，因为 next_due_at 没推进）。
			// 记录到 skipped 会让「没写成」变成「假装推进了」——那更糟，所以这里
			// 什么都不做，也不计入 probed（§7：只统计 SaveState 成功的行）。
			continue
		}
		w.stats.probed.Add(1)
		probedAccounts = append(probedAccounts, row.AccountID)
	}

	if len(skipped) > 0 {
		// **一次批量 UPDATE，不是 N 次。** 每个 AdvanceDue 都必须带**自己那行的**
		// rule_revision 与 identity_revision（B2：identity_revision 是账号级的）。
		// 返回值是观测面（命中行数），驱动不了控制流：命中 0 行与写失败对 worker 的
		// 后果相同——下一 tick 重新入选，都是「没有假装探过」。不记日志是因为这里
		// 没有可以据以行动的决策（spec §7：worker 不新增日志字段）。
		_, _ = w.store.AdvanceDueBulk(ctx, skipped)
	}

	// 批末：把本 tick 真探过的账号的账号级条件重算一次（§5.3 触发点①）。
	// 一次调用、一条聚合语句；失败只体现为 conditions_refreshed 的差额。
	w.refreshConditions(ctx, probedAccounts)
}

// refreshConditions 是批末条件重算（计数与 Service 共享）。
func (w *probeRuleWorker) refreshConditions(ctx context.Context, accountIDs []int64) {
	if len(accountIDs) == 0 {
		return
	}
	deleted, err := w.store.RefreshProbeConditions(ctx, accountIDs)
	if err != nil {
		return
	}
	w.stats.conditionsRefreshed.Add(int64(len(accountIDs)))
	w.stats.conditionsDeleted.Add(deleted)
}

// isProbeSkipBudget / isProbeLocalUnusable 是哨兵判定的两个小谓词。
//
// 写成函数而不是 inline errors.Is：worker 的分类分支要读起来是「三种跳过原因」，
// 而不是三行嵌套调用（这三种原因的处置与计数各不相同，合并会立刻失真）。
func isProbeSkipBudget(err error) bool { return errors.Is(err, errProbeSkipBudget) }

func isProbeLocalUnusable(err error) bool { return errors.Is(err, errProbeLocalUnusable) }

// skipRow 构造一条「本轮跳过」的推进事实。
//
// 两个 revision 都取自**这一行**（row），不是取自规则——identity_revision 是
// 账号级的，用规则或单一标量填满整批会让绝大多数行不命中（B2）。
func (w *probeRuleWorker) skipRow(rule domain.ProbeRule, row repository.DueRow, now time.Time) repository.AdvanceDue {
	return repository.AdvanceDue{
		RuleID:           rule.ID,
		AccountID:        row.AccountID,
		RuleRevision:     rule.Revision,
		IdentityRevision: row.IdentityRevision,
		NextDue:          now.Add(w.tick),
		Observed:         now,
	}
}

// ruleAccountScope 把规则的 owner_uid 翻成账号作用域。
//
// 0 = 平台规则 ⇒ 管理面全量（{Set:false}）；>0 ⇒ 供应商面（{Set:true}）。
// 这是 §3.2「禁止 context.Background() 现算」的落地：作用域来自**规则行**，
// 不是来自 tick 的 ctx（后台任务没有请求作用域）。
func ruleAccountScope(ownerUID int64) domain.AccountScope {
	if ownerUID > 0 {
		return domain.SupplierAccountScope(ownerUID)
	}
	return domain.PlatformAccountScope()
}

// ProbeRuleRunner 是规则巡检的后台执行体，满足组合根的 worker.Worker 三件套。
//
// 为什么需要这个导出壳：probeRuleWorker 是包内私有类型，而组合根（cmd/server）
// 只能拿到 worker.Worker 接口。**没有这层壳，worker 永远不会被 Start** ——
// 用户建了规则、接口全部通过，但巡检一次都不会跑，且没有任何报错。
// 这不是理论风险：本单的实现阶段就漏了接线，评审才抓到（Critical）。
type ProbeRuleRunner struct {
	w *probeRuleWorker
}

// Name 是 worker 的管理面名字（注册序与 /ops/workers 用它）。
func (r *ProbeRuleRunner) Name() string { return "probeRules" }

// Stats 满足 handler.StatsProvider（八计数；装配链路见 internal/handler/ops.go）。
func (r *ProbeRuleRunner) Stats() any {
	if r == nil || r.w == nil {
		return ProbeRuleRunnerStats{}
	}
	return r.w.stats.snapshot()
}

// Start 起后台循环。ctx 来自 worker.Manager，取消即退出（Run 内部 select ctx.Done）。
func (r *ProbeRuleRunner) Start(ctx context.Context) error {
	go r.w.Run(ctx)
	return nil
}

// Close 无需排空：每 tick 的工作都是有界且幂等的（未推进 next_due_at 的账号
// 下一 tick 会被重新选中），停机时丢掉半个 tick 不会留下不一致的状态。
func (r *ProbeRuleRunner) Close(context.Context) error { return nil }

// NewProbeRuleRunner 是组合根唯一入口（store 由 *repository.Repository 满足，
// prober 由 *Service 满足）。
//
// 返回 nil 当且仅当参数缺失。调用方必须把 nil 当成"不要注册"，
// 而不是注册一个空壳 —— 后者会让 /ops/workers 显示一个永不工作的 worker。
func NewProbeRuleRunner(store probeRuleStore, prober ruleProber) *ProbeRuleRunner {
	if store == nil || prober == nil {
		return nil
	}
	return &ProbeRuleRunner{w: newProbeRuleWorker(store, prober)}
}

// Run 是 worker 的主循环（阻塞直到 ctx 取消）。
//
// 每 tick 一次；tick 内有界（最多 规则数 × maxAccountsPerTickPerRule 次探测）。
func (w *probeRuleWorker) Run(ctx context.Context) {
	if w == nil || w.tick <= 0 {
		return
	}
	ticker := time.NewTicker(w.tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.Tick(ctx)
		}
	}
}

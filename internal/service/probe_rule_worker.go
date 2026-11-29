// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_worker.go 是探测规则的后台巡检（spec §3.8 的主循环）。
//
// 每次 tick、每条启用规则：
//
//	抢规则的跨实例锁（C4）
//	  → 一次 DueAndMissing 取候选（含从未探测过的账号，B1）
//	  → 逐个账号跑 ProbeAccountForRule（内部两道准入 C2/C1）
//	  → 真探过的写状态格；被跳过的一次批量推进 next_due_at（B2）
//	  → 放锁
//
// 两件容易做错的事，这里各有一个明确位置：
//
//  1. 「锁失败」与「预算不足」**语义相反**，绝不合并成一个分支：
//     锁失败 ⇒ 本 tick 完全不碰这条规则（别的实例在跑，它会推进 next_due_at）
//     预算不足 ⇒ **必须**推进 next_due_at（否则同账号每 tick 重试，永久饥饿）
//  2. 跳过推进必须**一次批量 UPDATE**，不在循环里逐条写。

import (
	"context"
	"errors"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/storeerr"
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
	ListEnabledProbeRules(ctx context.Context) ([]domain.ProbeRule, error)
	// GetGroup 只用于解析规则的**有效**分组（spec §9.1：软删的分组视同不存在，
	// 规则退化为「全部账号」）。它是读面方法——worker 因此仍然无法改分组。
	GetGroup(ctx context.Context, id int64) (*domain.Group, error)
	DueAndMissing(ctx context.Context, ruleID, ruleRevision int64, groupID *int64,
		ownerScope domain.AccountScope, now time.Time, limit int) ([]repository.DueRow, error)
	SaveState(ctx context.Context, state domain.ProbeRuleState) error
	AdvanceDueBulk(ctx context.Context, rows []repository.AdvanceDue) (int64, error)
	AcquireRuleTickLock(ctx context.Context, ruleID int64) (release func(), ok bool, err error)
}

// ruleProber 是 worker 需要的探测面（Service 满足它）。
//
// 只暴露 ProbeAccountForRule —— worker 因此**结构上不可能**调 ProbeAccount
// （人工测试路径，带 probe busy 语义）或原文通道。
type ruleProber interface {
	ProbeAccountForRule(ctx context.Context, rule domain.ProbeRule, accountID int64) (*domain.ProbeResult, error)
}

// probeRuleWorker 是规则巡检的执行体。
type probeRuleWorker struct {
	store  probeRuleStore
	prober ruleProber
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
	return &probeRuleWorker{
		store:  store,
		prober: prober,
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
	rules, err := w.store.ListEnabledProbeRules(ctx)
	if err != nil {
		// 规则列表读不出来（DB 故障）：本 tick 什么都不做。不推进任何 next_due_at
		// ——我们连「哪些账号该到期」都不知道。
		return
	}
	for _, rule := range rules {
		if ctx.Err() != nil {
			return
		}
		w.runRule(ctx, rule, now)
	}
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
		// 否则两个实例会把时间推两次）。
		return
	}
	defer release()
	w.runRuleBatch(ctx, rule, now)
}

// runRuleBatch 是本 tick 的实际执行：取候选 → 逐个探测 → 批量推进跳过项。
func (w *probeRuleWorker) runRuleBatch(ctx context.Context, rule domain.ProbeRule, now time.Time) {
	// 账号集合必须**带 owner scope 物化**（§3.2）：不能拿 context.Background()
	// 现算——AccountScopeFrom(background) 返回 {Set:false} ⇒ 全量放行。
	//
	// 规则的 owner_uid 决定作用域：0 = 平台规则（管理面全量），>0 = 供应商面。
	scope := ruleAccountScope(rule.OwnerUID)
	groupID, gerr := resolveProbeRuleGroupID(ctx, w.store, rule)
	if gerr != nil {
		// 分组存活状态读不出来（DB 故障）：本 tick 跳过这条规则（不探测、不推进）。
		//
		// **不**退化为全部账号：一次读库抖动就让「只探某分组」的规则去探该 owner
		// 名下全部账号，是**扩大**了实际探测范围（越权探测 + 成本放大），比
		// I-1 本身的「范围比界面窄」（只是漏探）更危险。跳过则范围与成本都不变，
		// 且下个 tick 会重试——与 ListErrorDoesNothing 同一条纪律。
		return
	}
	due, err := w.store.DueAndMissing(ctx, rule.ID, rule.Revision, groupID,
		scope, now, maxAccountsPerTickPerRule)
	if err != nil {
		return
	}
	if len(due) == 0 {
		return
	}

	// skipped 收集「本轮没探成」的行，最后**一次**批量推进（§3.7 ②）。
	skipped := make([]repository.AdvanceDue, 0, len(due))

	for _, row := range due {
		if ctx.Err() != nil {
			return
		}
		res, perr := w.prober.ProbeAccountForRule(ctx, rule, row.AccountID)
		switch {
		case perr != nil && probeRuleSkipError(perr):
			// 「忙」是 skip：不写判定列，只把 next_due_at 推后一个 tick。
			// **这是饥饿环唯一的解药**：跳过若不推进，该账号下一 tick 依然到期，
			// 永远排在固定子集后面。
			skipped = append(skipped, w.skipRow(rule, row, now))
			continue
		case perr != nil:
			// 真错（账号不存在/模型不适用/凭据缺失/DB 故障）：同样只推进到期时刻。
			// 不写判定列——这不是探测结论，不该污染降智计数。
			skipped = append(skipped, w.skipRow(rule, row, now))
			continue
		case res == nil:
			// 防御：探测面返回 (nil, nil) 是装配错误。按真错处理。
			skipped = append(skipped, w.skipRow(rule, row, now))
			continue
		}

		// 真探过了：判定 + 写状态格。
		verdict := domain.Judge(rule, *res, row.PrevState(rule.ID))
		nextDue := now.Add(time.Duration(rule.IntervalS+jitterSeconds(rule.ID, row.AccountID, rule.IntervalS)) * time.Second)
		state := domain.ProbeRuleState{
			RuleID:                    rule.ID,
			AccountID:                 row.AccountID,
			IdentityRevision:          row.IdentityRevision,
			RuleRevision:              rule.Revision,
			Outcome:                   verdict.Outcome,
			Reason:                    verdict.Reason,
			ConsecutiveFailures:       verdict.ConsecutiveFailures,
			ConsecutiveAnswerFailures: verdict.ConsecutiveAnswerFailures,
			NextDueAt:                 nextDue,
			ObservedAt:                now,
		}
		if err := w.store.SaveState(ctx, state); err != nil {
			// 写入失败：不重试（下一 tick 会重新选中它，因为 next_due_at 没推进）。
			// 记录到 skipped 会让「没写成」变成「假装推进了」——那更糟，所以这里
			// 什么都不做。
			continue
		}
	}

	if len(skipped) > 0 {
		// **一次批量 UPDATE，不是 N 次。** 每个 AdvanceDue 都必须带**自己那行的**
		// rule_revision 与 identity_revision（B2：identity_revision 是账号级的）。
		// 返回值是观测面（命中行数），驱动不了控制流：命中 0 行与写失败对 worker 的
		// 后果相同——下一 tick 重新入选，都是「没有假装探过」。不记日志是因为这里
		// 没有可以据以行动的决策（spec §7：worker 不新增日志字段）。
		_, _ = w.store.AdvanceDueBulk(ctx, skipped)
	}
}

// resolveProbeRuleGroupID 解析规则的**有效**分组（spec §9.1，I-1）。
//
// 硬删与软删是同一个业务事件（「这个分组不再存在」）的两种表达，语义必须一致：
// 分组不再存活时，规则作用于该 owner 名下**全部**账号。硬删由 FK
// `ON DELETE SET NULL` 自动把 group_id 置 NULL；软删不触发外键，因此在这里把
// 「指向已软删分组的 id」解析成 nil。
//
// 返回值对应 DueAndMissing 的三态谓词（NULL = 不过滤、0 = 未分组、>0 = 该组）：
//
//	rule.GroupID == nil      ⇒ nil        本来就不分组
//	*rule.GroupID == 0       ⇒ nil        「未分组」语义，**不查库**
//	GetGroup ⇒ ErrNotFound   ⇒ nil        分组已不存在 ⇒ 退化为全部账号
//	g.DeletedAt != nil       ⇒ nil        已软删 ⇒ 退化为全部账号
//	其它错误                 ⇒ 返回错误   DB 故障：**不猜**「全部账号」
//	否则                     ⇒ rule.GroupID
//
// 为什么 ErrNotFound 与 DB 故障必须**分开**：spec §9.1 把「分组不存在」与「已软删」
// 并列为同一条退化规则（传 nil），只对「读失败（DB 故障）」裁定中止。把缺失也当成
// 中止，会让一条指向已被清理分组的规则永久静默停摆——那正是硬删路径（FK
// ON DELETE SET NULL）**不会**发生的事，等于让两种删除语义再次分叉。
//
// 这是**唯一**一份「软删 ⇒ nil」的判断。巡检（worker）与人工测试
// （RunProbeRuleOnce → probeRuleAccountInScope / firstProbeRuleAccount）都走这里：
// 同一个分组在「测试」与「实际巡检」下命中集不同，是 I-1 在读面的另一半。两边只在
// **错误处理**上分叉——worker 是后台 tick，读不出存活状态就跳过该规则、下个 tick
// 重试；人工路径把错误返回给调用方。
//
// 为什么**不能**改 DueAndMissing 在 EXISTS 里加 `groups.deleted_at IS NULL`：
// 那会让软删后命中 0 个账号 —— 探测静默停摆，与硬删的「退化为全部」直接矛盾。
// 三态语义必须在 DueAndMissing 之外保持，它拿到 *int64 无法自行区分「调用方要
// 全部」与「调用方要某组」。
//
// 为什么提成自由函数而不是 Service 方法：唯一依赖是 `GetGroup`，它恰好同时在
// probeRuleStore（worker 的窄接口）与 Service 的复合 Store 上，因此接收该接口即可
// 让两条路径共享同一份实现——不给 Service 加方法、不新增间接层、不复制判断。
func resolveProbeRuleGroupID(ctx context.Context, store interface {
	GetGroup(ctx context.Context, id int64) (*domain.Group, error)
}, rule domain.ProbeRule) (*int64, error) {
	if rule.GroupID == nil {
		return nil, nil
	}
	// *rule.GroupID == 0 在**存储面不可能存在**：probe_rules.group_id 是
	// `REFERENCES groups(id)`，groups.id 自增从 1 起 ⇒ 0 会被 23503 拒绝；写入面
	// validateProbeRuleInput 也已把 0 归一成 NULL。因此规则路径永远看不到 &0，
	// 这个分支是**防御性**的：万一有路径构造出 &0，传 nil 比让 0 落到 DueAndMissing
	// 的 `NOT EXISTS` 分支（= 不在任何一个组里 = 探 0 个账号）安全得多。
	//
	// ⚠ **不要**把它改成 `return rule.GroupID`。DueAndMissing 的 `=0` 分支是
	// `NOT EXISTS (group_id = ...)`（「不在任何组里」），不是「全部账号」；把 0
	// 原样传下去会让这条规则静默停摆（探 0 个账号，看起来像「没到期」）。
	//
	// 为什么 0 不查库：GetGroup(0) 必然 ErrNotFound，若让它走到「退化为 nil」就把
	// 「未分组」偷换成了「全部账号」——两个语义在 DueAndMissing 里走不同分支。
	if *rule.GroupID == 0 {
		return nil, nil
	}
	g, err := store.GetGroup(ctx, *rule.GroupID)
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			// 分组行已不存在：与软删同一个业务事件（「这个分组不再存在」）⇒
			// 退化为全部账号。中止会在这里与硬删路径分叉。
			return nil, nil
		}
		// DB 故障：我们**不知道**这个分组是否还存活，因此不能猜它是「全部账号」。
		// 由调用方处置：worker 跳过本 tick（下个 tick 重试，范围与成本不变），
		// 人工测试把错误返回给用户。
		return nil, mapRepoErr(err)
	}
	if g == nil || g.DeletedAt != nil {
		return nil, nil
	}
	return rule.GroupID, nil
}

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

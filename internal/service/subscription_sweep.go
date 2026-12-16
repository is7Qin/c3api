// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// subscription_sweep.go 是订阅制的**生命周期 sweep worker**（任务 spec
// `subscription-sweep` 切片 E2；设计 `subscription-plans` v14 §7.5/§9/§12）。
//
// 它每 tick 跑**一趟有界批**（`limit=200`，不循环到 0）的四个动作，外加一个**墙钟
// 低频**维护动作：
//
//	A 排期/已付首单到点开通   → issue(首槽) + `scheduled_activated`
//	B 自动续费（余额/已付单/免单）→ issue(下一槽) + `renewed`
//	C 到期 / 宽限用尽收口     → close(open, expire) + 显式 expired + `expired`
//	D 弃单 pending 清理       → `CancelAbandonedPurchasePendings` + `checkout_abandoned`
//	                            （同一语句也关掉挂在终态订阅上/无订阅的孤儿未决单）
//	E 事件保留期清理（每 ≥1h 一次，spec 切片 F）→ 有界 DELETE + `events_pruned`
//
// 下个 tick 继续上一批的剩余，因此单轮时长有界（≈ 4×200 个订阅事务），不会因为积压
// 而无限拉长一轮（那会让 /ops 的 `last_success_unix_ms` 变成谎言，也让停机预算失效）。
//
// # 为什么 worker 在 `internal/service` 而不是 `internal/worker`
//
// 三个原语（`issueTx` / `closeCycleTx` / `recomputeStatusTx`）是**私有方法**，且它们
// 的调用点必须与「发放/收口/状态派生」的单一实现同包才能保证「一份实现」（设计
// §7.3 的「收口点唯一」）。把它们抽成接口再注入，只会让「谁在什么锁序下调用」变成
// 运行期才知道的事；同包直调让锁序与调用点在一个文件里可读。
// `importgraph` 允许 `internal/service → internal/worker`（邮件 worker 先例）。
//
// # 锁序（每个订阅一个事务，第一节永远是订阅行）
//
//	sweep 的订阅事务：`subscriptions`（`GetSubscriptionForUpdate` = 聚合根）
//	                  → `subscription_cycles`（收口 / 发放）
//	                  → `temp_balances`（收口读剩余额 / 发放新行）
//	                  → `users`（续费条件扣款）
//	                  → `subscriptions`（时间真值 / 状态 / 条款）
//
// 这与 `repository.go` 的 `SubscriptionTxStore` 注释里那条「严格序」（cycles →
// temp → users → subscriptions）**不冲突**：sweep 先拿订阅行锁是**聚合根先锁**，
// 它是履约分支之外的**第三处**（另两处在履约与升级），登记在
// `internal/repository/AGENTS.md`。要点是**不反向锁既有行**：
//   - 收口（cycles→temp）在扣款（users）**之前**（设计 §7.3/§7.5：「扣余额前必须先
//     完成收口/作废」）；
//   - 扣完 users 之后只 **INSERT 新行**（新周期 + 新授信）——新行不是反向锁（别的
//     车道在提交前看不到它），与升级路径同款。
//
// 已知的**已接受残留**：sweep 持订阅行锁时 `MarkOrderPaidNoCode` 更新 `orders`，
// 与履约分支的「锁订单 → 锁订阅」构成 (orders, subscriptions) ABBA ⇒ 偶发 40P01。
// 处置是 `withSubscriptionWriteRetry`（40P01/55P03，总尝试 3 次）＋ 下一 tick 重试
// （所有动作幂等）。这一条登记在 `internal/repository/AGENTS.md`。
//
// # 幂等（设计 §9 的清单在 sweep 侧如何落地）
//
//   - 发放：`subscription_cycles` 的 `UNIQUE (subscription_id, cycle_index, segment)` +
//     `ON CONFLICT DO NOTHING`（`issueTx` 的三态 `issued|already|skipped`）；
//   - 续费单：先 `ListPaidOrdersForSlot`（**全部**已付单，挑本用户最早一张）再
//     `GetPendingOrderForSlot`（**本用户**的未决单），复用不重建；
//   - 收口：`closeCycleTx` 的 `settled_at IS NULL` 谓词；
//   - 状态：每订阅事务第一句就是行锁 + 事务内复核候选谓词（跨实例重复的防线是行锁，
//     不是列表查询）；
//   - 弃单清理：一条 `UPDATE … NOT EXISTS(有效未决单)`（谓词单源在 repository）。
//
// # 失效（每批一次，不每订阅一次）
//
// 订阅写路径的共同后果是「组资格 / 并发 floor 的输入变了」⇒ 必须置 `Keys` 位（设计
// §10 第 15 条）。sweep 的批可能包含上百个订阅，逐订阅 `publish` 会把 NOTIFY 打爆，
// 因此**每个动作批结束后合并发布一次**：`inv.Keys()`（本地立即生效）+ `publish{Users,
// Keys}`（跨实例）。批内**部分订阅失败也照发**——成功的那部分已经改了库，漏发会让
// 别的实例继续用陈旧权益（失败的那部分下一 tick 重试，届时成功会再发一次）。
//
// # 可观测性
//
// `Stats()` 返回 `SubscriptionSweepStats`（14 个 json 键，见 `openapi.yaml` 的
// `WorkerStatus.stats` 字段清单）。**同步义务**：增删改字段必须同步
// openapi 注释 + `web/src/locales/{en,zh}.ts` 的 `ops.stats.<键>` +
// `locales.test.ts` 的 DYNAMIC_SENTINELS。
//
// 指标每轮算一次并缓存（spec §1.8）：查询失败**保留旧值** + Warn，绝不阻塞动作——
// 面板值不是资金真值，收口/续费才是。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

const (
	// subscriptionSweepBatchLimit 单趟批量上限（spec §1.3：四个动作各一趟，limit=200）。
	// 不是配置键：调大它会直接拉长单轮时长与停机预算。
	subscriptionSweepBatchLimit = 200

	// defaultSubscriptionSweepIntervalSeconds 动态间隔的回落值（与
	// `domain` 的 settings 默认值同源：`subscription.sweep_interval_seconds` = 60）。
	defaultSubscriptionSweepIntervalSeconds int64 = 60
	// minSubscriptionSweepIntervalSeconds 动态间隔的下限（settings 注册表 Min=10；
	// 库里若出现更小的脏值，这里兜住——否则 sweep 会退化成忙等）。
	minSubscriptionSweepIntervalSeconds int64 = 10

	// subscriptionSweepErrorMaxChars `last_error` 的最大长度：一轮可能有 200 个订阅
	// 各自失败，把 200 条错误全部塞进 /ops 的 JSON 会让面板不可读（也放大响应体）。
	subscriptionSweepErrorMaxChars = 300

	// subscriptionSweepPruneEvery 事件保留期清理的最小节拍（**墙钟**，不是轮数：
	// 间隔 60s 时按轮数算等于每 60 轮一次，改配置后语义会漂）。
	subscriptionSweepPruneEvery = time.Hour
	// subscriptionSweepPruneBatch 单轮删除的事件行数上限（有界：一条 DELETE 扫全表
	// 会把低频维护变成一次长事务；删不完的下一轮继续）。
	subscriptionSweepPruneBatch = 500
	// subscriptionSweepEventRetentionDefaultDays 保留天数缺省（与 settings 注册表的
	// `subscription.events_retention_days` 默认值 365 同源）。
	subscriptionSweepEventRetentionDefaultDays int64 = 365
	// subscriptionSweepEventRetentionMinDays 保留天数下限（注册表 Min=30；库里的脏值
	// 不得让保留期退化到「几乎删光」）。
	subscriptionSweepEventRetentionMinDays int64 = 30
	// subscriptionSweepEventRetentionMaxDays 保留天数**溢出安全**上界（100 年）：
	// 不是保留期口径，只保证 `now − N 天` 在 time/timestamptz 里可表示（脏值不得
	// 让 AddDate 溢出成荒谬的 cutoff）。
	subscriptionSweepEventRetentionMaxDays int64 = 36500

	// subscriptionSweepSlowRoundThreshold 单轮耗时的告警阈值（spec §5 的行为项：慢轮必须
	// 在日志里看得见）。**不是配置键**——它只决定「是否 Warn」，不改变任何行为；
	// 调它不该需要重启进程才知道效果，所以是常量。
	subscriptionSweepSlowRoundThreshold = 5 * time.Second
)

// SubscriptionSweepStore 是 sweep 的**候选集与指标**窄端口（spec §4.1）。
//
// 方向固定：实现 → 契约。生产实现 = `*repository.Repository`（装配点见
// `cmd/server/wiring_run.go` 的编译期断言）；`internal/service` 因此不需要把八条
// 查询塞进 `Store` 复合面（那会让 service 的 fakeStore 多背八个空实现）。
//
// 这里**不**包含事务面方法：每订阅事务走 `w.svc.store.WithTx` +
// `repository.TxStore`（同包直调私有原语，spec §1.1 明确不引入接口注入）。
type SubscriptionSweepStore interface {
	// ListSweepActivationIDs 动作 A 的候选（排期到点 / 已付首单未发放）。
	ListSweepActivationIDs(ctx context.Context, now time.Time, limit int) ([]int64, error)
	// ListSweepRenewalIDs 动作 B 的候选（auto_renew 到期；active 优先）。
	ListSweepRenewalIDs(ctx context.Context, now time.Time, limit int) ([]int64, error)
	// ListSweepExpiryIDs 动作 C 的候选（到期 / 宽限用尽）。
	ListSweepExpiryIDs(ctx context.Context, now time.Time, limit int) ([]int64, error)
	// ListSweepAbandonedUserIDs 动作 D 的候选（有陈旧 purchase-pending 行的用户）。
	ListSweepAbandonedUserIDs(ctx context.Context, now time.Time, limit int) ([]int64, error)
	// SubscriptionIssueLagSeconds 续费积压秒数（`auto_renew` 且已过期的最老期末）。
	SubscriptionIssueLagSeconds(ctx context.Context, now time.Time) (int64, error)
	// ReclaimBacklogRows 孤儿授信回收的积压行数（与回收语句同一谓词）。
	ReclaimBacklogRows(ctx context.Context) (int64, error)
	// RenewalPendingOrderCount 未决续费单数（`cycle_index > 0`，排除 checkout 首单）。
	RenewalPendingOrderCount(ctx context.Context) (int64, error)
	// WalletCreditAgeSeconds 在用授信的最大账龄秒数。
	WalletCreditAgeSeconds(ctx context.Context, now time.Time) (int64, error)
	// PruneSubscriptionEvents 删除 `created_at < cutoff` 的最多 batch 行审计事件，
	// 返回实际删除行数（spec 切片 F §4.3）。只删 `subscription_events`。
	PruneSubscriptionEvents(ctx context.Context, cutoff time.Time, batch int) (int64, error)
}

// SweepResult 单轮四动作的计数（`SweepOnce` 的返回值；Stats 的累计源）。
type SweepResult struct {
	// Activated 动作 A 本次真正发放的订阅数。
	Activated int64
	// Renewed 动作 B 本次成功续发（含 paid 单补发 / 余额扣款 / admin 免单）的订阅数。
	Renewed int64
	// Expired 动作 C 收口为 expired 的订阅数，**加上**三条终止路径（动作 A 的
	// `activation_lag`、动作 B 的 `renewal_lag` 与 `proration_zero`）——后三条把行落成
	// `canceled` + `canceled_at`（权益回收），所以本计数是「终止数」而不是「status 列
	// 落 expired 的行数」。
	Expired int64
	// Insufficient 动作 B 因余额不足留下 pending 单的订阅数。
	Insufficient int64
	// Abandoned 动作 D 被置 canceled 的陈旧 pending 行数（行数，不是用户数）。
	Abandoned int64
	// EventsPruned 本次保留期清理删除的审计事件行数（0 = 本轮没到清理节拍/无可删）。
	EventsPruned int64
	// Failures 本次失败的订阅动作数（每条已单独 Warn；不含被 ctx 取消的轮）。
	Failures int64
}

// SubscriptionSweepStats `/ops/workers` 的 stats 快照（读侧无锁拷贝）。
//
// 计数一律**进程内累计**（重启归零）+ int64：与 `TempReclaimStats`/`FlusherStats`
// 同一口径。json 键是消费方契约（前端 `ops.stats.<键>` 与 openapi 字段清单按此对齐）。
type SubscriptionSweepStats struct {
	// Runs 已执行的 sweep 轮数（含失败轮与被 ctx 取消中断的轮）。
	Runs int64 `json:"runs"`
	// Failures 累计失败的订阅动作数（含四条候选查询本身的失败）。
	Failures int64 `json:"failures"`
	// Renewed 累计成功续发数。
	Renewed int64 `json:"renewed"`
	// Expired 累计**终止收口**的订阅数：动作 C 的到期/宽限用尽，**加上**三条终止
	// 路径——动作 A 的 `activation_lag`、动作 B 的 `renewal_lag` 与 `proration_zero`
	// （每条各写一次 `expired` 事件，是 F 终止率的来源）。**指标口径是「终止数」**：
	// 三条终止路径把行的 `status` 落成 `canceled` + `canceled_at`（权益回收），所以
	// 本计数不等于 `subscriptions.status='expired'` 的行数。余额不足留 pending 归
	// `Insufficient`，**不**进本计数（即使派生状态最终也落 expired）。
	Expired int64 `json:"expired"`
	// Activated 累计首次发放数（排期到点 / 已付首单补发）。
	Activated int64 `json:"activated"`
	// Insufficient 累计「余额不足 ⇒ 订单留 pending」次数。
	Insufficient int64 `json:"insufficient"`
	// Abandoned 累计清理的陈旧 pending 行数。
	Abandoned int64 `json:"abandoned"`
	// LastSuccessUnixMs 最近一次**整轮无错**的时刻（毫秒）；0 = 从未成功。
	LastSuccessUnixMs int64 `json:"last_success_unix_ms"`
	// LastError 最近一次失败的错误文本（成功轮**保留**最后一条，便于事后排查；
	// 只含仓储包装错误，不含 SQL/参数；超长截断）。空 = 从未失败（omitempty）。
	LastError string `json:"last_error,omitempty"`
	// IssueLagSeconds 续费积压秒数（`auto_renew AND canceled_at IS NULL AND
	// status IN ('active','grace') AND period_end < now` 的最大差值；0 = 无积压）。
	// **终态排除**（`expired`/`canceled`，与仓储 SQL 同义）：终态行的 `period_end` 恒在
	// 过去，计入后取值随历史订阅单调增长，「0 = 无积压」永远不成立。查询失败保留旧值。
	IssueLagSeconds int64 `json:"issue_lag_seconds"`
	// ReclaimBacklogRows 孤儿授信回收积压行数（与回收语句同一谓词）。
	ReclaimBacklogRows int64 `json:"reclaim_backlog_rows"`
	// RenewalPendingOrders 未决续费单数（`cycle_index > 0`；排除 checkout 首单；只算
	// **关联订阅非终态**的单——`JOIN subscriptions … status NOT IN ('expired','canceled')`，
	// 已终态订阅的未决续费单永远不会再被 sweep 推进）。
	RenewalPendingOrders int64 `json:"renewal_pending_orders"`
	// WalletCreditAgeSeconds 在用授信的最大账龄秒数（0 = 没有在用授信）。
	WalletCreditAgeSeconds int64 `json:"wallet_credit_age_seconds"`
	// EventsPruned 累计按保留期删除的审计事件行数（`subscription_events`；
	// 清理是墙钟 ≥1h 的低频动作，单轮最多 500 行）。
	EventsPruned int64 `json:"events_pruned"`
}

// SubscriptionSweepWorker 订阅生命周期 sweep 循环（Name="subscription-sweep"）。
//
// 零值安全：`&SubscriptionSweepWorker{}` 的 `Name/Stats/Close` 均不 panic，
// `Start` 返回「未配置」错误（不启动空转循环）。构造请用
// `NewSubscriptionSweepWorker`。
type SubscriptionSweepWorker struct {
	svc   *Service
	store SubscriptionSweepStore
	log   *logx.Logger
	// now/wait 可注入（测试）：now 固定时间基准（边界数学确定性），wait 替代真实
	// timer（测试免等真实时间）。默认实现见 `sweepWait`/`time.Now`。
	now  func() time.Time
	wait func(ctx context.Context, d time.Duration) error

	started  atomic.Bool
	loopDone <-chan struct{}

	// statsMu/stats 观测面：低频写、读侧拷贝（与 TempReclaimStats 同款，不用
	// atomic 多连击，避免「计数与 last_success 不同帧」的撕裂观测）。
	statsMu sync.Mutex
	stats   SubscriptionSweepStats
	// lastPrune 上次事件保留期清理的（业务）时刻；零值 = 从未清理 ⇒ 首轮即清理。
	// **只由轮循环单线程访问**（SweepOnce 不并发调用；Close 等循环退出），故不加锁。
	lastPrune time.Time
}

// NewSubscriptionSweepWorker 构造 sweep worker。
//
// `svc` 提供事务载体与三个私有原语（issue/close/recompute），`store` 提供候选集与
// 指标查询；两者都由组合根注入（生产 = `svc` + `*repository.Repository`）。
func NewSubscriptionSweepWorker(svc *Service, store SubscriptionSweepStore, log *logx.Logger) *SubscriptionSweepWorker {
	return &SubscriptionSweepWorker{svc: svc, store: store, log: log, now: time.Now, wait: sweepWait}
}

// Name worker.Worker 契约（装配期槽名是 `subscriptionSweep`，运维面/日志名是
// `subscription-sweep`——两者刻意不同：槽名是注册序的格，Name 是稳定标识）。
func (w *SubscriptionSweepWorker) Name() string { return "subscription-sweep" }

// Start 非阻塞启动 sweep 循环（首轮在循环体内立即执行，不等第一个 tick）。
// 运行中重复 Start 返回错误（照 `TempReclaimWorker`：`started` 由 Close 复位，
// Close 之后可再次 Start）。
func (w *SubscriptionSweepWorker) Start(ctx context.Context) error {
	if w == nil {
		return fmt.Errorf("subscription sweep worker: nil receiver")
	}
	if w.svc == nil || w.store == nil {
		return fmt.Errorf("subscription sweep worker: not configured (service/store missing)")
	}
	if !w.started.CompareAndSwap(false, true) {
		return fmt.Errorf("subscription sweep worker: already started")
	}
	w.loopDone = worker.GoLoop(ctx, w.Name(), w.log, w.loop)
	return nil
}

// loop 周期循环：**每轮结束按 settings 现读间隔重臂 timer**（照 `pricing/worker.go`
// 的 cronLoop：settings 快照读，无热加载通道 ⇒ 变更在下一轮生效）。
//
// 为什么不用固定 Ticker：`subscription.sweep_interval_seconds` 是运行时设置，改它
// 必须在下一次重臂时生效（否则要重启进程）；而 Ticker 的周期是构造期常量。
func (w *SubscriptionSweepWorker) loop(ctx context.Context) {
	for {
		w.sweep(ctx)
		if err := w.wait(ctx, w.interval()); err != nil {
			return // ctx 取消（优雅退出）
		}
	}
}

// interval 现读设置里的 sweep 间隔（缺省 60s，下限 10s）。
//
// `settingIntOr` 已把「缺失/0」落回 fallback；这里再夹一次下限，是因为 settings 注册
// 表的 `Min` 只拦 HTTP 写入——库里若有更小的历史脏值，sweep 会退化成忙等。
func (w *SubscriptionSweepWorker) interval() time.Duration {
	secs := defaultSubscriptionSweepIntervalSeconds
	if w != nil && w.svc != nil {
		secs = w.svc.settingIntOr(domain.SettingSubscriptionSweepIntervalSeconds,
			defaultSubscriptionSweepIntervalSeconds)
	}
	if secs < minSubscriptionSweepIntervalSeconds {
		secs = minSubscriptionSweepIntervalSeconds
	}
	return time.Duration(secs) * time.Second
}

// sweepWait 默认等待：timer 到点返回 nil；ctx 取消返回 ctx.Err()。
func sweepWait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// sweep 一轮：跑四个动作 + 刷新一次指标 + 记账。
//
// 记账语义（与 `TempReclaimWorker` 对齐）：
//   - ctx 取消打断的轮：`runs++`，**既不计失败也不计成功**、不写 `last_error`、
//     不推进 `last_success`（停机取消不是业务失败）；
//   - 有错（任一步查询失败 / 任一订阅动作失败）：`failures` 累加 + 写 `last_error`；
//   - 整轮无错：推进 `last_success_unix_ms`。
func (w *SubscriptionSweepWorker) sweep(ctx context.Context) {
	// 真实时钟量单轮耗时：`w.now` 是**业务时间基准**（测试注入固定夹具），拿它算
	// 耗时会恒等于 0 或负值。两者刻意分开。
	started := time.Now()
	now := w.currentTime()
	res, runErr := w.SweepOnce(ctx, now)
	canceled := ctx.Err() != nil ||
		(runErr != nil && (errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded)))

	// 被 ctx 取消的轮不刷指标：停机时的查询只会失败并留下 4 条无谓 Warn。
	var metrics sweepMetrics
	if !canceled {
		metrics = w.readMetrics(ctx, now)
	}

	w.statsMu.Lock()
	w.stats.Runs++
	w.stats.Failures += res.Failures
	w.stats.Renewed += res.Renewed
	w.stats.Expired += res.Expired
	w.stats.Activated += res.Activated
	w.stats.Insufficient += res.Insufficient
	w.stats.Abandoned += res.Abandoned
	w.stats.EventsPruned += res.EventsPruned
	if metrics.issueLagOK {
		w.stats.IssueLagSeconds = metrics.issueLag
	}
	if metrics.reclaimOK {
		w.stats.ReclaimBacklogRows = metrics.reclaim
	}
	if metrics.renewalOrdersOK {
		w.stats.RenewalPendingOrders = metrics.renewalOrders
	}
	if metrics.walletAgeOK {
		w.stats.WalletCreditAgeSeconds = metrics.walletAge
	}
	switch {
	case runErr != nil && !canceled:
		w.stats.LastError = sweepErrorText(runErr)
	case runErr == nil:
		w.stats.LastSuccessUnixMs = w.currentTime().UnixMilli()
	}
	w.statsMu.Unlock()

	// 慢轮告警（spec §5 的行为项）：超过阈值就 Warn 一次，带上 took_ms 与本轮计数，
	// 便于和候选积压/订阅总数对照。**不**带 lane（这是轮级日志，不是某个订阅的动作），
	// **不**新增 Stats 键（/ops 的 14 键是前端与 openapi 的契约）。
	if took := time.Since(started); sweepRoundIsSlow(took) {
		w.warn("subscription sweep round exceeded the slow-round threshold",
			logx.Int64("took_ms", took.Milliseconds()),
			logx.Int64("activated", res.Activated), logx.Int64("renewed", res.Renewed),
			logx.Int64("expired", res.Expired), logx.Int64("insufficient", res.Insufficient),
			logx.Int64("abandoned", res.Abandoned), logx.Int64("failures", res.Failures))
	}

	if runErr != nil && !canceled {
		w.warn("subscription sweep round failed; retrying next tick", logx.Error(runErr))
		return
	}
	if res.Activated+res.Renewed+res.Expired+res.Insufficient+res.Abandoned > 0 {
		w.info("subscription sweep round",
			logx.Int64("activated", res.Activated), logx.Int64("renewed", res.Renewed),
			logx.Int64("expired", res.Expired), logx.Int64("insufficient", res.Insufficient),
			logx.Int64("abandoned", res.Abandoned))
	}
}

// sweepRoundIsSlow 单轮是否超过慢轮阈值。
//
// 独立成纯谓词是为了让「阈值边界」可以被单测直接钉住（造一个真的慢轮需要 sleep 或
// 注入时钟，两者都不该进测试）；`sweep` 只负责取耗时与写日志。
func sweepRoundIsSlow(took time.Duration) bool {
	return took >= subscriptionSweepSlowRoundThreshold
}

// sweepMetrics 一次指标快照（每字段独立 ok：单条失败只保留该字段旧值）。
type sweepMetrics struct {
	issueLag        int64
	issueLagOK      bool
	reclaim         int64
	reclaimOK       bool
	renewalOrders   int64
	renewalOrdersOK bool
	walletAge       int64
	walletAgeOK     bool
}

// readMetrics 每轮读一次四条指标（spec §1.8：查询失败保留旧值 + Warn，不阻塞动作）。
func (w *SubscriptionSweepWorker) readMetrics(ctx context.Context, now time.Time) sweepMetrics {
	var m sweepMetrics
	if w == nil || w.store == nil {
		return m
	}
	if v, err := w.store.SubscriptionIssueLagSeconds(ctx, now); err != nil {
		w.warnMetric("issue_lag_seconds", err)
	} else {
		m.issueLag, m.issueLagOK = v, true
	}
	if v, err := w.store.ReclaimBacklogRows(ctx); err != nil {
		w.warnMetric("reclaim_backlog_rows", err)
	} else {
		m.reclaim, m.reclaimOK = v, true
	}
	if v, err := w.store.RenewalPendingOrderCount(ctx); err != nil {
		w.warnMetric("renewal_pending_orders", err)
	} else {
		m.renewalOrders, m.renewalOrdersOK = v, true
	}
	if v, err := w.store.WalletCreditAgeSeconds(ctx, now); err != nil {
		w.warnMetric("wallet_credit_age_seconds", err)
	} else {
		m.walletAge, m.walletAgeOK = v, true
	}
	return m
}

// SweepOnce 执行**一趟**四动作有界批（A→B→C→D，各 `limit=200`）+ 低频事件清理，
// 返回计数与合并错误。
//
// 语义（spec §1.3/§4.2；E 见 spec 切片 F §4.3）：
//   - 每一步只查一次候选集、只处理这一批，**不循环到 0**（下个 tick 继续）；
//   - 某一步的候选查询失败 ⇒ Warn + 继续下一步（`returned error` 里带上）；
//   - 单个订阅失败 ⇒ Warn + `Failures++` + 继续同批的下一个；
//   - **E（事件保留期清理）不参与错误合并**：它是维护动作，失败只 Warn + 保留旧计数，
//     绝不让一轮业务动作因为清理失败被记成失败轮（`last_success` 不被维护动作污染）；
//   - 返回值只在「整轮无错」时为 nil（被 ctx 取消时返回 `context.Canceled`）。
func (w *SubscriptionSweepWorker) SweepOnce(ctx context.Context, now time.Time) (SweepResult, error) {
	var res SweepResult
	if w == nil || w.svc == nil || w.store == nil {
		return res, fmt.Errorf("subscription sweep worker: not configured (service/store missing)")
	}
	now = now.UTC()
	var errs []error

	// --- A 排期/已付首单到点开通 ---
	ids, err := w.store.ListSweepActivationIDs(ctx, now, subscriptionSweepBatchLimit)
	if err != nil {
		w.warn("subscription sweep: list activation candidates failed", logx.Error(err))
		res.Failures++
		errs = append(errs, err)
	} else {
		changed := int64(0)
		for _, id := range ids {
			if ctx.Err() != nil {
				return res, errors.Join(append(errs, ctx.Err())...)
			}
			outcome, actErr := w.activateOne(ctx, id, now)
			switch {
			case sweepIsGone(actErr):
				// 候选与锁之间行被删/被别的实例处理：不是失败。
			case actErr != nil:
				// spec §4.2：**该订阅** Warn + failure++，然后继续同批的下一个。
				w.warn("subscription sweep: activation failed", logx.String("lane", "issue"),
					logx.Int64("subscription_id", id), logx.Error(actErr))
				res.Failures++
				errs = append(errs, fmt.Errorf("activate subscription %d: %w", id, actErr))
			case outcome == sweepActivateIssued:
				res.Activated++
				changed++
			case outcome == sweepActivateExpired:
				res.Expired++
				changed++
			}
		}
		w.publishBatch(ctx, changed)
	}

	// --- B 自动续费 ---
	ids, err = w.store.ListSweepRenewalIDs(ctx, now, subscriptionSweepBatchLimit)
	if err != nil {
		w.warn("subscription sweep: list renewal candidates failed", logx.Error(err))
		res.Failures++
		errs = append(errs, err)
	} else {
		changed := int64(0)
		for _, id := range ids {
			if ctx.Err() != nil {
				return res, errors.Join(append(errs, ctx.Err())...)
			}
			outcome, reminder, renewErr := w.renewOne(ctx, id, now)
			switch {
			case sweepIsGone(renewErr):
			case renewErr != nil:
				w.warn("subscription sweep: renewal failed", logx.String("lane", "renew"),
					logx.Int64("subscription_id", id), logx.Error(renewErr))
				res.Failures++
				errs = append(errs, fmt.Errorf("renew subscription %d: %w", id, renewErr))
			default:
				// 事务**已提交**（`renewErr == nil`）才把续费提醒交给邮件 worker：
				// 事务内入队会留下「邮件发了、续费回滚了」的窗口。`reminder` 只在
				// 「新建 pending 单」那一轮非 nil ⇒ 每周期至多一封（E3-3/E3-4）。
				w.enqueueRenewalMail(ctx, id, reminder)
				switch outcome {
				case sweepRenewed:
					res.Renewed++
					changed++
				case sweepInsufficient:
					res.Insufficient++
					changed++ // 订单/状态变了 ⇒ 权益输入可能变（grace）
				case sweepRenewExpired:
					res.Expired++
					changed++
				}
			}
		}
		w.publishBatch(ctx, changed)
	}

	// --- C 到期 / 宽限用尽 ---
	ids, err = w.store.ListSweepExpiryIDs(ctx, now, subscriptionSweepBatchLimit)
	if err != nil {
		w.warn("subscription sweep: list expiry candidates failed", logx.Error(err))
		res.Failures++
		errs = append(errs, err)
	} else {
		changed := int64(0)
		for _, id := range ids {
			if ctx.Err() != nil {
				return res, errors.Join(append(errs, ctx.Err())...)
			}
			ok, expErr := w.expireOne(ctx, id, now)
			switch {
			case sweepIsGone(expErr):
			case expErr != nil:
				w.warn("subscription sweep: expiry failed", logx.String("lane", "expire"),
					logx.Int64("subscription_id", id), logx.Error(expErr))
				res.Failures++
				errs = append(errs, fmt.Errorf("expire subscription %d: %w", id, expErr))
			case ok:
				res.Expired++
				changed++
			}
		}
		w.publishBatch(ctx, changed)
	}

	// --- D 弃单 pending 清理 ---
	users, err := w.store.ListSweepAbandonedUserIDs(ctx, now, subscriptionSweepBatchLimit)
	if err != nil {
		w.warn("subscription sweep: list abandoned candidates failed", logx.Error(err))
		res.Failures++
		errs = append(errs, err)
	} else {
		changed := int64(0)
		for _, userID := range users {
			if ctx.Err() != nil {
				return res, errors.Join(append(errs, ctx.Err())...)
			}
			n, cleanupErr := w.cleanupAbandoned(ctx, userID)
			switch {
			case sweepIsGone(cleanupErr):
			case cleanupErr != nil:
				w.warn("subscription sweep: abandoned cleanup failed", logx.String("lane", "reclaim"),
					logx.Int64("user_id", userID), logx.Error(cleanupErr))
				res.Failures++
				errs = append(errs, fmt.Errorf("clean abandoned pendings for user %d: %w", userID, cleanupErr))
			default:
				res.Abandoned += n
				changed += n
			}
		}
		w.publishBatch(ctx, changed)
	}

	// --- E 事件保留期清理（墙钟 ≥1h 的低频维护；spec 切片 F §4.3） ---
	//
	// 与 A–D 的两点不同：① 节拍是**墙钟**（不是轮数——间隔可配，按轮数会漂）；
	// ② 失败只 Warn，不写 `Failures`/`last_error`（维护动作失败不该把业务轮标记成
	// 失败，否则 /ops 的 `last_success_unix_ms` 会被一次清理故障拖住）。
	if ctx.Err() == nil && w.pruneDue(now) {
		// 尝试即计节拍：失败也等下个 1h，不逐轮重试（保留期是 365 天量级的表，
		// 少删一小时无业务影响；逐轮重试会在 DB 抖动时刷 Warn）。
		w.lastPrune = now
		pruned, pruneErr := w.pruneEvents(ctx, now)
		switch {
		case pruneErr != nil:
			w.warn("subscription sweep: event retention prune failed; retrying next hour",
				logx.Error(pruneErr))
		default:
			res.EventsPruned = pruned
		}
	}

	if len(errs) == 0 {
		return res, nil
	}
	return res, errors.Join(errs...)
}

// pruneDue 本轮是否到事件清理节拍（墙钟判据：距上次清理 ≥1h；零值 = 从未清理）。
//
// 独立成谓词是为了让「首轮清理 / 未到节拍 / 到节拍」三种边界能被单测直接钉住
// （`TestSubscriptionSweepPruneEvery`），不必读 worker 内部状态。
func (w *SubscriptionSweepWorker) pruneDue(now time.Time) bool {
	if w == nil {
		return false
	}
	if w.lastPrune.IsZero() {
		return true
	}
	return now.Sub(w.lastPrune) >= subscriptionSweepPruneEvery
}

// pruneEvents 按 `subscription.events_retention_days` 算 cutoff 并删除一批过期事件。
//
// cutoff = `now − retention_days`（**业务时钟**：与 sweep 的其余判定同源，测试注入
// 固定时间即可确定性断言）。保留天数走 `settingIntOr`（缺省 365），并夹到注册表
// Min=30——脏值不得把保留期缩到「几乎删光」。
//
// 单批有界（500 行）：删不完的下一小时继续。**只删 `subscription_events`**——
// 「保留期外事件不可审计」是已声明的代价（disclaimer 第 4 条），账本表不动。
func (w *SubscriptionSweepWorker) pruneEvents(ctx context.Context, now time.Time) (int64, error) {
	days := w.svc.settingIntOr(domain.SettingSubscriptionEventsRetentionDays,
		subscriptionSweepEventRetentionDefaultDays)
	if days < subscriptionSweepEventRetentionMinDays {
		days = subscriptionSweepEventRetentionMinDays
	}
	if days > subscriptionSweepEventRetentionMaxDays {
		days = subscriptionSweepEventRetentionMaxDays
	}
	cutoff := now.UTC().AddDate(0, 0, -int(days))
	return w.store.PruneSubscriptionEvents(ctx, cutoff, subscriptionSweepPruneBatch)
}

// ---------- 动作 A：排期 / 已付首单开通 ----------

// sweepActivateOutcome 动作 A 的单订阅结局。
type sweepActivateOutcome int

const (
	// sweepActivateNone 本事务无事可做（未到点 / 已发放 / 无已付单等）。
	sweepActivateNone sweepActivateOutcome = iota
	// sweepActivateIssued 首次发放成功。
	sweepActivateIssued
	// sweepActivateExpired 首期整期已过 ⇒ **终止**这一行（lag 路径：`canceled_at` +
	// `status='canceled'`，权益回收；事件仍是 `expired(reason=activation_lag)`）。
	//
	// 它与 `Issued` 一样**改了库**，因此必须计入「本批有变更」（否则批级失效不发布，
	// 别的实例会继续用陈旧权益）并且计入 /ops 的 `expired`（终止数口径）。
	sweepActivateExpired
)

// activateOne 在一个订阅事务里执行动作 A。
func (w *SubscriptionSweepWorker) activateOne(ctx context.Context, subID int64, now time.Time) (sweepActivateOutcome, error) {
	outcome := sweepActivateNone
	err := w.subTx(ctx, func(tx repository.TxStore) error {
		outcome = sweepActivateNone
		sub, err := tx.GetSubscriptionForUpdate(ctx, subID)
		if err != nil {
			return err
		}
		// 事务内复核（跨实例重复的唯一防线：列表查询与本事务之间行可能已变）。
		if !sweepActivationCandidate(sub, now) {
			return nil
		}
		cycles, err := tx.ListCycles(ctx, sub.ID)
		if err != nil {
			return err
		}
		if len(cycles) > 0 {
			return nil // 已有周期行 ⇒ 已发放（幂等）
		}
		// lag：整期已过 ⇒ **不发放**（设计 §7.2「整周期已过则不补发」）。
		//
		// 这里的边界就是 `issueTx` 会用的那一个：无周期行时 `cycleBoundary` 恒返回
		// `(period_start, period_end)`，而建行时 `period_end = B_1`（由 `started_at`
		// 唯一决定）⇒ `now >= period_end` 等价于「`B_1 <= now`」。
		if !sub.PeriodEnd.After(now) {
			if err := w.activationLagTx(ctx, tx, sub, now); err != nil {
				return err
			}
			outcome = sweepActivateExpired
			return nil
		}
		if sub.Source == domain.SubscriptionSourceAdmin {
			// 管理员免单：首期 `charged_amount=0`（与 `CreateSubscription` 立即开通
			// 那条路径逐字一致 ⇒ 排期到点与立即开通产出同样的周期行）。
			issued, issueErr := w.svc.issueTx(ctx, tx, sub, 0, 0, nil, 0,
				domain.SubscriptionActorWorker, 0, now)
			if issueErr != nil {
				return issueErr
			}
			switch issued {
			case IssueOutcomeIssued:
				if err := w.svc.insertEventTx(ctx, tx, sub.ID, 0,
					domain.SubscriptionEventScheduledActivated, domain.SubscriptionActorWorker, 0,
					map[string]any{"source": "admin", "charged_units": 0}); err != nil {
					return err
				}
				outcome = sweepActivateIssued
			case IssueOutcomeSkipped:
				// 折算为 0 / 折算不足（`issueTx` 已写 `cycle_skipped`）：这一期没有东西
				// 可发 ⇒ **不得**记成 `scheduled_activated`（那会让 /ops 的 activated 撒谎）。
				// 与已付单分支同款（L9-1）：不终止的话这一行永远没有周期行、永远在 A 的
				// 候选集里，每个 tick 再写一遍 `cycle_skipped`。
				if err := w.terminateSkippedSlotTx(ctx, tx, sub, now); err != nil {
					return err
				}
				if err := w.svc.insertEventTx(ctx, tx, sub.ID, 0,
					domain.SubscriptionEventExpired, domain.SubscriptionActorWorker, 0,
					map[string]any{"reason": "proration_zero"}); err != nil {
					return err
				}
				outcome = sweepActivateExpired
				return nil
			}
			return nil
		}
		// 采购行：必须有**同槽 paid 未发放**的订单（候选谓词只保证「同用户有已付单」）。
		//
		// 取「属于本用户的**最早**一张」发放，其余每一张写审计（评审 B 的 Low 2）：
		// 同槽多张 paid 只可能来自历史/并发异常，但**跨用户**的脏单不得挡住本用户那张
		// 已付单（否则钱收了、每 tick 只写 user_mismatch、一分授信也发不出去）。
		paidOrders, err := tx.ListPaidOrdersForSlot(ctx, sub.ID, 0, 0)
		if err != nil {
			return err
		}
		paid, err := w.selectSlotPaidOrder(ctx, tx, sub, paidOrders, 0, "issue")
		if err != nil {
			return err
		}
		if paid == nil {
			return nil // 没有属于本用户的已付单（别人的单已写 user_mismatch 审计）⇒ 下一 tick 再看
		}
		issued, issueErr := w.issueRenewalTx(ctx, tx, sub, 0, paid, "purchase", renewalIssueSilent, now)
		if issueErr != nil {
			return issueErr
		}
		switch issued {
		case sweepRenewed:
			// 正常发放：成功事件由本动作写（`scheduled_activated`，不是 `renewed`）。
		case sweepRenewExpired:
			// 折算不足 ⇒ `issueRenewalTx` 已终止这一行（close + 关全槽未决单 +
			// 显式 expired + `late_payment_manual` + `expired`，见其文档）。钱已收，
			// 但这一期没有授信可发：计入 `expired`，且**不得**记 `scheduled_activated`。
			outcome = sweepActivateExpired
			return nil
		default:
			// already：并发补发（`issueRenewalTx` 已写 `double_pay` 审计）。
			return nil
		}
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, 0,
			domain.SubscriptionEventScheduledActivated, domain.SubscriptionActorWorker, 0,
			map[string]any{
				"source": "purchase", "order_id": paid.ID,
				"charged_units": paid.CreditMilli,
			}); err != nil {
			return err
		}
		outcome = sweepActivateIssued
		return nil
	})
	return outcome, err
}

// activationLagTx 动作 A 的滞后收口：**不**发放、**不**建单，直接把行**终止**
// （`terminateSkippedSlotTx`：收口无周期行时是 no-op → 关全槽未决单 → `SetCanceledAt`），
// 然后写 `cycle_skipped(reason=activation_lag)` → `expired(reason=activation_lag)`。
//
// 为什么是显式终止而不是 `recomputeStatusTx`：派生式对
// `auto_renew=true && grace_days>0` 的行会落 `grace`（`period_end + grace` 之内），
// 于是 A 的下个 tick 会再次命中同一行、B 也会命中——每 tick 写一遍事件。这里的语义
// 是「首期整期已过 ⇒ 这行没有可发放的周期」，唯一正确的落库终态是**终止**（spec §1.4 M3）。
//
// **为什么落 `canceled` + `canceled_at` 而不是只写 `status='expired'`（权益回收）**：
// 与折算不足那条终止同因（见 `terminateSkippedSlotTx`）——`status='expired'` 且
// `canceled_at IS NULL` 时，`domain.EffectiveSubscriptionStatus` 在
// `period_end + grace` 之内派生的仍是 **`grace`**（`auto_renew=true && grace_days>0`
// 的行；A 的 lag 只要 `period_end <= now < period_end + grace` 就命中，例如 30 天套餐
// 配 30 天宽限的迟到首期）⇒ `SubscriptionGrantsEntitlement` 为真 ⇒ 组资格/并发 floor
// **没回收**；并且任何付款回调的 `recomputeStatusTx` 会把派生值（grace/active）写回
// `status` 列 ⇒ 行重新落进 A 的候选（`status NOT IN ('expired','canceled')` 且无周期行）
// ⇒ 再终止一次，**每笔付款一对事件**、`/ops` 的 `expired` 重复计数。两列成对写后派生
// 恒为 `canceled`：权益立即回收、候选不再命中、付款回调走既有 ④「终态 ⇒ 不复活」。
//
// **事件词仍是 `expired(reason=activation_lag)`**（F 终止率的来源，与动作 B 的
// `renewal_lag` / 折算不足的 `proration_zero` 同款）：事件词表表达「这条订阅到此为止」，
// 状态列表达「权益此刻是否算数」——两者不要求同名（见 `terminateSkippedSlotTx`）。
// 幂等由候选谓词保证——行落终态之后 A 不再把它选为候选，因此这两条事件天然只写一次。
func (w *SubscriptionSweepWorker) activationLagTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, now time.Time) error {
	paidOrders, err := tx.ListPaidOrdersForSlot(ctx, sub.ID, 0, 0)
	if err != nil {
		return err
	}
	if len(paidOrders) > 0 {
		// 整期已过 ⇒ 这一槽**不会**再发放；已收的钱必须留人工处置痕迹（最早一张即可，
		// 其余同槽单同样是人工退款的对象，不改变"这一行已终止"的事实）。
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, 0,
			domain.SubscriptionEventLatePaymentManual, domain.SubscriptionActorWorker, 0,
			map[string]any{"reason": "activation_lag", "order_id": paidOrders[0].ID}); err != nil {
			return err
		}
	}
	// 终止（`SetCanceledAt` 两列成对写 + 关全槽未决单，L9-2/0024）：这一行永远不会再发放，
	// 权益必须立即回收（只写 `status='expired'` 会让宽限窗口内的派生仍是 `grace`，
	// 见函数注释），用户订单列表里的「待支付」也不能留着（付了钱也只会得到一条
	// `late_payment_manual`）。
	if err := w.terminateSkippedSlotTx(ctx, tx, sub, now); err != nil {
		return err
	}
	detail := map[string]any{"reason": "activation_lag"}
	if err := w.svc.insertEventTx(ctx, tx, sub.ID, 0,
		domain.SubscriptionEventCycleSkipped, domain.SubscriptionActorWorker, 0,
		detail); err != nil {
		return err
	}
	return w.svc.insertEventTx(ctx, tx, sub.ID, 0,
		domain.SubscriptionEventExpired, domain.SubscriptionActorWorker, 0,
		detail)
}

// sweepActivationCandidate 动作 A 的事务内复核（与 repository 的候选谓词同义，
// **paid 单那一半**在事务里单独查——它需要一个 `FOR UPDATE` 之后的同连接读）。
func sweepActivationCandidate(sub *domain.Subscription, now time.Time) bool {
	if sub == nil {
		return false
	}
	if sub.CanceledAt != nil {
		return false
	}
	if sub.Status == domain.SubscriptionStatusExpired || sub.Status == domain.SubscriptionStatusCanceled {
		return false
	}
	return !sub.StartedAt.After(now)
}

// ---------- 动作 B：自动续费 ----------

// sweepRenewOutcome 动作 B 的单订阅结局。
type sweepRenewOutcome int

const (
	// sweepRenewNone 本事务无事可做（已终态 / 未到点 / 交给动作 C 收口等）。
	sweepRenewNone sweepRenewOutcome = iota
	// sweepRenewed 成功续发（新周期已建）。
	sweepRenewed
	// sweepInsufficient 余额不足：订单留 pending，状态按宽限规则落 grace/expired。
	sweepInsufficient
	// sweepRenewExpired 整周期已过（lag）或这一槽发不出授信 ⇒ 不续费、**终止**这一行
	// （`canceled_at` + `status='canceled'`，权益回收；事件仍是 `expired(reason=...)`）。
	sweepRenewExpired
)

// renewalFailedMail 待入队的「续费失败/宽限」提醒载荷（E3，设计 §7.5 的邮件提醒）。
//
// 它**不是** `MailSendTask`：收件人（`users.email`）在**事务提交之后**才解析——
// 事务里只做续费本身要做的读写，不为了一封提醒邮件多一次用户读取（也避免在持订阅
// 行锁时打开第二条读路径）。`SweepOnce` 拿到非 nil 的载荷后走
// `enqueueRenewalMail` 补齐 `To` 并入队。
//
// **只在 `renewWithBalanceTx` 的 newOrder 分支产生**（新建 pending 单那一次）：复用
// 同一张 pending 单的后续 tick 不再命中，这就是「每周期至多一封、幂等」的全部来源。
type renewalFailedMail struct {
	userID    int64
	planName  string
	periodEnd time.Time
	graceDays int
	amount    int64
}

// renewalMailPeriodEndLayout 提醒邮件 `{{period_end}}` 的格式。
//
// RFC3339 **带时区偏移**：仓库没有既有的邮件日期格式先例（spec §11），而 `2006-01-02`
// 这类日期格式在跨时区锚点下会串日。偏移由订阅锚点时区（`subLocation()`）决定，
// 见 `enqueueRenewalMail`；worker 侧只做字符串替换，不再推导时区。
const renewalMailPeriodEndLayout = time.RFC3339

// renewOne 在一个订阅事务里执行动作 B（顺序照 spec §1.5 钉死：先判 lag，再进
// paid 单 / 扣款 / grace 三分支）。
//
// 第二个返回值是**动作 B 的提醒邮件载荷**（E3）：只有「余额不足且**新建** pending 单」
// 那一轮才是非 nil（复用 pending / 余额足 / 免单 / 已付单补发都返回 nil）。调用方
// `SweepOnce` 在**事务提交成功后**（`err == nil`）才入队——事务里入队等于把「邮件已
// 发出、续费却回滚」变成可能。
//
// 每次尝试（重试）都重置载荷：`withSubscriptionWriteRetry` 会重跑整个闭包，上一次
// 尝试攒下的载荷不能带进重试（否则一单失败可能带出两封提醒）。
func (w *SubscriptionSweepWorker) renewOne(ctx context.Context, subID int64, now time.Time) (sweepRenewOutcome, *renewalFailedMail, error) {
	outcome := sweepRenewNone
	var mail *renewalFailedMail
	err := w.subTx(ctx, func(tx repository.TxStore) error {
		outcome = sweepRenewNone
		mail = nil
		sub, err := tx.GetSubscriptionForUpdate(ctx, subID)
		if err != nil {
			return err
		}
		if !sweepRenewalCandidate(sub, now) {
			return nil
		}
		// 派生状态复核（与 `recomputeStatusTx` 同一份判据）：只挡 `canceled`。
		//
		// **不能**在这里要求派生状态 ∈ {active, grace}：`grace_days=0` 的订阅在
		// `period_end` 那一刻派生就是 `expired`，那样会把「grace_days=0 的默认套餐」
		// 的自动续费整体关掉（spec §1.5 的 C 修复）。宽限用尽由下面的 (iii) 分支
		// 跳过——那是另一条判据（`grace_days>0 && now >= period_end+grace`）。
		st := domain.EffectiveSubscriptionStatus(sub.Status, sub.Source, sub.StartedAt,
			sub.PeriodEnd, sub.AutoRenew, sub.GraceDays, sub.CanceledAt, now)
		if st == domain.SubscriptionStatusCanceled {
			return nil
		}
		cycles, err := tx.ListCycles(ctx, sub.ID)
		if err != nil {
			return err
		}
		if len(cycles) == 0 {
			return nil // 候选谓词要求 EXISTS(cycle)；留动作 A
		}
		next := nextIssueSlot(cycles)
		nextBoundary, err := w.svc.nextBoundary(sub)
		if err != nil {
			return err
		}
		// ① lag：下一整周期已过（`B_{k+2} <= now`）⇒ 不续费、不扣款、不补发（A21）。
		if !nextBoundary.After(now) {
			outcome = sweepRenewExpired
			return w.renewalLagTx(ctx, tx, sub, next, now)
		}
		// ② 同槽已付未发放单 ⇒ **无条件补发**（不扣款、不建单）。
		// 取「属于本用户的最早一张」，其余写审计（`double_pay` / `user_mismatch`）。
		paidOrders, err := tx.ListPaidOrdersForSlot(ctx, sub.ID, next, 0)
		if err != nil {
			return err
		}
		paid, err := w.selectSlotPaidOrder(ctx, tx, sub, paidOrders, next, "renew")
		if err != nil {
			return err
		}
		if paid != nil {
			// 钱已经收了：这是补发，不是续费失败 ⇒ 不带提醒邮件。
			outcome, err = w.renewFromPaidOrderTx(ctx, tx, sub, next, paid, now)
			return err
		}
		// ③ 宽限用尽 ⇒ 不尝试（由动作 C 收口）。
		if sub.GraceDays > 0 && !now.Before(domain.EffectiveEnd(sub.PeriodEnd, true, sub.GraceDays)) {
			return nil
		}
		// ④ 尝试续费：admin 免单，purchase 走余额条件扣款。
		if sub.Source == domain.SubscriptionSourceAdmin {
			// 免单续发不存在「余额不足」⇒ 不带提醒邮件。
			outcome, err = w.renewFreeTx(ctx, tx, sub, next, now)
			return err
		}
		outcome, mail, err = w.renewWithBalanceTx(ctx, tx, sub, next, now)
		return err
	})
	// 0024 的槽级唯一冲突（见 `errPendingSlotConflict`）在这里翻译成可预期失败：
	// 事务已经整体回滚（PG 在 23505 之后无法继续），所以「吞掉并继续」只能在**事务外**
	// 做。返回 nil 错误 ⇒ 调用方（`SweepOnce`）不计 `Failures`、不追加 errs；Warn 是
	// 这件事唯一的可观测信号。
	//
	// 只有 `pendingSlotConflictErr` 打上的哨兵会走到这里（= 真正的 23505）；外键/其它
	// conflict 原样落在下面那行 ⇒ 计 `Failures` + `last_error`（评审 B 的 L8）。
	if errors.Is(err, errPendingSlotConflict) {
		w.warn("subscription sweep: renewal order blocked by another pending order on the slot",
			logx.String("lane", "renew"), logx.Int64("subscription_id", subID),
			logx.String("reason", "pending_slot_conflict"), logx.Error(err))
		return sweepRenewNone, nil, nil
	}
	return outcome, mail, err
}

// enqueueRenewalMail 把「续费失败/宽限」提醒交给邮件 worker（E3，设计 §7.5 的邮件
// 提醒）。调用点只有一个：`SweepOnce` 动作 B 的 **`err == nil`** 分支，即续费事务
// **提交之后**。
//
// # 幂等
//
// 幂等来自上游：`reminder` 只在 `renewWithBalanceTx` 的 **newOrder 分支**（本次真的
// 新建了 pending 续费单）非 nil。复用同一张 pending 单的后续 tick、余额足、免单、
// 已付单补发、事务失败一律是 nil ⇒ 每周期至多一封，重跑/多实例不会重复发。
//
// # 失败面一律静默跳过（不计 `Failures`）
//
//   - 未装配 `MailEnqueue`（降级构造 / 测试替身）⇒ Debug；
//   - 邮件通道未配置完整（`enabled && host && from && port`，即
//     `settingssnap.MailConfig().ok == false`）⇒ Debug。**不能只判 mail.enabled**：
//     只开开关不填 SMTP 时 worker 侧 `deliver` 会退化成 `ErrMailNotConfigured`，
//     于是每个续费失败都白占一次队列表位与三次重试；
//   - 用户没有邮箱或用户行读不到 ⇒ Debug（`GetUser` 真实错误是 Warn）；
//   - `Enqueue` 返回错误 ⇒ Warn（**不回滚续费**：钱/周期已经提交，邮件只是投递面）。
//
// 这些都不进 `res.Failures`：邮件是投递面，不是续费的前置。把「运营没配 SMTP」变成
// `/ops` 的健康告警会让真正的续费故障被淹没（与 `errRenewalPriceSkipped` 同口径）。
//
// # 队列满 = 至多一封
//
// `MailWorker.Enqueue` 在队列满时返回 `ErrMailQueueFull` 并丢任务：续费提醒与验证码
// **共用**同一条 `ch`（cap 256），一轮最坏 200 封会占满它，之后到的验证码同样被拒
// （spec §1 的「200 封/轮会排在验证码前」= 已知且已接受的取舍，不改队列语义）。
// 这里**不重试、不补发**：丢了就是丢了，下一个周期会有新的一封。要「必达」得加新
// 车道与重试策略——那是另一个切片（spec §11）。
//
// # 隐私
//
// 日志只有 `lane` / `mail` / `subscription_id` / `reason`（+ 错误对象）：**不落邮箱、
// 不落正文、不落模板变量**。`mailer_worker_privacy_test.go` 是 worker 侧的先例，
// sweep 侧的形状门在 `subscription_sweep_test.go`
// （`TestSubscriptionSweepMailPrivacyShape`）。
func (w *SubscriptionSweepWorker) enqueueRenewalMail(ctx context.Context, subID int64, reminder *renewalFailedMail) {
	if reminder == nil || w == nil || w.svc == nil {
		return
	}
	svc := w.svc
	// Debug 是**预期内**的跳过（没配邮件 / 没邮箱），Warn 只留给真实错误。
	skipDebug := func(reason string) {
		if !w.log.DebugEnabled() {
			return
		}
		w.log.Debug("subscription sweep: renewal reminder skipped",
			logx.String("lane", "renew"), logx.String("mail", "skipped"),
			logx.Int64("subscription_id", subID), logx.String("reason", reason))
	}
	if svc.mailEnqueue == nil {
		skipDebug("mail_not_configured")
		return
	}
	if _, _, _, _, _, _, ok := svc.mailConfig(); !ok {
		skipDebug("mail_not_configured")
		return
	}
	user, err := svc.store.GetUser(ctx, reminder.userID)
	if err != nil {
		w.warn("subscription sweep: renewal reminder skipped (load user failed)",
			logx.String("lane", "renew"), logx.String("mail", "skipped"),
			logx.Int64("subscription_id", subID), logx.String("reason", "user_lookup_failed"),
			logx.Error(err))
		return
	}
	if user == nil || user.Email == "" {
		skipDebug("user_email_missing")
		return
	}
	task := MailSendTask{
		To:           user.Email,
		Purpose:      domain.EmailTemplateSubscriptionRenewalFailed,
		PlanName:     reminder.planName,
		PeriodEnd:    reminder.periodEnd.In(svc.subLocation()).Format(renewalMailPeriodEndLayout),
		GraceDays:    reminder.graceDays,
		AmountMillis: reminder.amount,
	}
	if err := svc.mailEnqueue.Enqueue(task); err != nil {
		// 队列满（`ErrMailQueueFull`）是既定语义：丢弃、不补发、不回滚续费。
		w.warn("subscription sweep: renewal reminder enqueue failed",
			logx.String("lane", "renew"), logx.String("mail", "skipped"),
			logx.Int64("subscription_id", subID), logx.String("reason", "enqueue_failed"),
			logx.Error(err))
		return
	}
	w.log.Info("subscription sweep: renewal reminder enqueued",
		logx.String("lane", "renew"), logx.String("mail", "enqueued"),
		logx.Int64("subscription_id", subID))
}

// sweepRenewalCandidate 动作 B 的事务内复核（与 repository 的候选谓词同义）。
func sweepRenewalCandidate(sub *domain.Subscription, now time.Time) bool {
	if sub == nil {
		return false
	}
	if sub.CanceledAt != nil || !sub.AutoRenew {
		return false
	}
	if sub.PeriodEnd.After(now) {
		return false
	}
	return sub.Status == domain.SubscriptionStatusActive || sub.Status == domain.SubscriptionStatusGrace
}

// renewalLagTx 动作 B 的滞后收口（整周期已过）：
//
//	paid 单存在 ⇒ 保持 paid + `late_payment_manual`（人工处置）
//	终止（收口 → 关全槽未决单 → `SetCanceledAt`）→ `cycle_skipped(renewal_lag)` →
//	`expired(renewal_lag)`
//
// 与动作 A 同理，**不能**用 `recomputeStatusTx` 落状态（grace 会把它留在 grace 里，
// 于是每 tick 重来一次，事件表被写爆）。
//
// **为什么落 `canceled` + `canceled_at` 而不是只写 `status='expired'`（权益回收）**：
// lag 的触发条件是 `now >= period_end + period`，但 `grace_days` 与周期长度是**两个
// 独立条款**（菜单允许 0..30 天宽限 + 短周期套餐）——`grace_days > period` 时 `now` 仍
// 落在 `period_end + grace` 之内 ⇒ `status='expired'` 且 `canceled_at IS NULL` 的行
// 派生仍是 **`grace`** ⇒ 权益（组资格/并发 floor）没回收；付款回调的 `recomputeStatusTx`
// 还会把 grace 写回 `status` 列 ⇒ 行重新落进 B 的候选（`status IN ('active','grace')`）
// ⇒ 再终止一次，**每笔付款一对事件**、`/ops` 的 `expired` 重复计数。收口走
// `terminateSkippedSlotTx`（`canceled_at` + `status='canceled'` 成对写）后派生恒为
// `canceled`：权益立即回收、候选不再命中、付款回调走既有 ④「终态 ⇒ 不复活」。
//
// **事件词仍是 `expired(reason=renewal_lag)`**（F 终止率的来源）：事件词表表达「这条
// 订阅到此为止」，状态列表达「权益此刻是否算数」——两个面不要求同名（见
// `terminateSkippedSlotTx`）。
func (w *SubscriptionSweepWorker) renewalLagTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, next int, now time.Time) error {
	paidOrders, err := tx.ListPaidOrdersForSlot(ctx, sub.ID, next, 0)
	if err != nil {
		return err
	}
	if len(paidOrders) > 0 {
		// 整期已过 ⇒ 这一槽不会再发放；已收的钱保持 `paid` 并留人工处置痕迹。
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
			domain.SubscriptionEventLatePaymentManual, domain.SubscriptionActorWorker, 0,
			map[string]any{"reason": "renewal_lag", "order_id": paidOrders[0].ID}); err != nil {
			return err
		}
	}
	// 终止 = 收口未收口周期 → 关**全槽**未决单 → `SetCanceledAt`（权益回收，见函数注释）。
	if err := w.terminateSkippedSlotTx(ctx, tx, sub, now); err != nil {
		return err
	}
	if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
		domain.SubscriptionEventCycleSkipped, domain.SubscriptionActorWorker, 0,
		map[string]any{"reason": "renewal_lag"}); err != nil {
		return err
	}
	return w.svc.insertEventTx(ctx, tx, sub.ID, next,
		domain.SubscriptionEventExpired, domain.SubscriptionActorWorker, 0,
		map[string]any{"reason": "renewal_lag"})
}

// renewFromPaidOrderTx 动作 B 的「已付未发放」分支：不扣款、不建单，只补发。
//
// 钱在支付回调那一刻就落定了（`orders.status='paid'`，或提前付款只置 paid 等边界），
// 这里再扣一次就是**双扣**（E2-3 的核心判据）。
func (w *SubscriptionSweepWorker) renewFromPaidOrderTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, next int, paid *domain.Order, now time.Time) (sweepRenewOutcome, error) {
	if err := w.closeRenewalCycleTx(ctx, tx, sub); err != nil {
		return sweepRenewNone, err
	}
	return w.issueRenewalTx(ctx, tx, sub, next, paid, "paid_order", renewalIssueAudit, now)
}

// renewalPrice 续费价（设计 D6）：`renew_at_current_price && plan 未软删` ⇒ `plan.price`，
// 否则 `subscriptions.price`（成交锁定价）。plan 软删 ⇒ 一律回落锁定价（不让软删目录
// 影响扣款）。
//
// 判据顺序是契约（评审 B 的 Low 1）：**先按 D6 算最终价，再判可否收费**。旧实现先用
// `sub.Price <= 0` 报 `ErrInternal`，于是 `renew_at_current_price` 的套餐配一条
// `subscriptions.price = 0` 的存量行（admin 免单/历史数据）会每个 tick 都失败一次，
// 而它本来应该按现价正常收费。
//
// 最终价 `<= 0` ⇒ 返回 `errRenewalPriceSkipped`（**不是** `ErrInternal`）：跳过本轮、
// 不计失败。判据落在最终价上而不是 `sub.Price` 上，是因为「有没有可收的钱」只由最终价
// 决定。
//
// 第二个返回值是续费提醒邮件用的**套餐显示名**（E3）：它和价格出自**同一次**
// `GetPlan`——`{{plan_name}}` 需要套餐名，但为了一封提醒邮件再查一次目录是不必要的
// 往返（spec §4.2「不新增查询」）。plan 行软删/缺失 ⇒ `#<plan_id>`（见
// `renewalPlanName`）。
func (w *SubscriptionSweepWorker) renewalPrice(ctx context.Context, sub *domain.Subscription) (int64, string, error) {
	price := sub.Price
	plan, err := w.svc.store.GetPlan(ctx, sub.PlanID)
	if err != nil {
		if !sweepIsGone(err) {
			return 0, "", err
		}
		// 套餐行已消失（历史脏数据）：用成交锁定价继续续费，绝不让续费因为目录缺失
		// 而每 tick 失败（那会让整个自动续费面停摆）。
		plan = nil
	} else if plan.RenewAtCurrentPrice && plan.DeletedAt == nil {
		price = plan.Price
	}
	if price <= 0 {
		return 0, "", fmt.Errorf("%w: subscription %d plan %d price=%d",
			errRenewalPriceSkipped, sub.ID, sub.PlanID, price)
	}
	return price, renewalPlanName(plan, sub.PlanID), nil
}

// renewalPlanName 续费提醒模板的 `{{plan_name}}`：套餐行存在**且未软删**才用它的
// 名字，否则回落 `#<plan_id>`（软删目录不参与命名，与 D6 对价格的处理同一口径；
// 这里只做投影，不查库）。
func renewalPlanName(plan *domain.SubscriptionPlan, planID int64) string {
	if plan == nil || plan.DeletedAt != nil || plan.Name == "" {
		return "#" + strconv.FormatInt(planID, 10)
	}
	return plan.Name
}

// errRenewalPriceSkipped 续费最终价 <= 0 ⇒ 本轮**跳过**续费尝试（不是故障）。
//
// 为什么是哨兵而不是 `ErrInternal`（评审 B 的 Low 1）：`subscriptions.price = 0` 是
// 合法存量（admin 免单行、历史脏数据），`renewalPrice` 每个 tick 都会跑一次 ⇒
// `ErrInternal` 会让 `/ops` 的 `failures` 每 tick 涨一次、`last_error` 永远非空，
// 真正的故障被淹没。跳过的语义是对的：没有可收的钱，就没有可发的周期，等人改条款
// 或补单。
var errRenewalPriceSkipped = errors.New("service: subscription renewal price is not payable")

// errPendingSlotConflict 续费单建不出来：该 (订阅, 槽, 段) 已有一张未决订阅单
// （0024 的 `orders_one_pending_segment` 拒绝第二张），而那张单属于**别的用户**——
// E2 裁决不复用他人单（别人的未决单不构成扣本用户余额的授权）。
//
// 它是**可预期失败**而不是故障：`renewOne` 在事务外把它翻成 Warn + `sweepRenewNone`
// 并返回 nil ⇒ 不计 `Failures`、不污染 `/ops` 的 `last_error`（一条历史脏数据不该把
// 整轮健康面拖红），也不计 money 错（事务整体回滚，一行都没写）。下一轮仍会命中并再
// Warn 一次——这就是运维该看见的信号（人工清理，或等对方的单过期后被
// `CancelAbandonedPurchasePendings` 收掉）。
//
// 计数（「每轮跳过了几次」）**没有**进 `Stats()`：新增统计键要同步 openapi + 两份
// locales + `DYNAMIC_SENTINELS`，属另一个切片；登记在 backlog（见
// `internal/service/AGENTS.md` 的 sweep 节）。
var errPendingSlotConflict = errors.New("service: subscription renewal order blocked by a pending order on the same slot")

// pendingSlotConflictErr 把建续费单的失败翻译成上面那枚哨兵——**只认唯一违规**
// （评审 B 的 L8）。
//
// 仓储把 23505（唯一冲突）与 23503（外键竞态）都归一成 `ErrConflict`，两者对用户面
// 都是 409，但这里必须分开：
//   - **23505** 是 0024 的槽级唯一（或 `orders_out_trade_no_key` 撞号）⇒ 可预期失败，
//     交给 `renewOne` 在事务外 Warn 并跳过；
//   - **23503**（订阅/用户被并发删掉）与其它 conflict 是**真实失败**：标成
//     `pending_slot_conflict` 会让 `/ops` 永远看不到它（不计 `Failures`），故障被
//     一条「预期冲突」的 Warn 掩盖。所以原样返回，由调用方计入 `Failures`。
func pendingSlotConflictErr(subID int64, cycle int, err error) error {
	if repository.IsUniqueViolation(err) {
		return fmt.Errorf("%w: subscription %d slot %d: %w",
			errPendingSlotConflict, subID, cycle, err)
	}
	return err
}

// renewFreeTx 动作 B 的 admin 免单续发：不建订单、`charged_amount=0`。
//
// `sub.Price` 由 `issueRenewalTx` 置为实收价（0）——`issueTx` 用它写 `cycles.price`
// （A24「记录实收价」），**不落库** `subscriptions.price`。
func (w *SubscriptionSweepWorker) renewFreeTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, next int, now time.Time) (sweepRenewOutcome, error) {
	if err := w.closeRenewalCycleTx(ctx, tx, sub); err != nil {
		return sweepRenewNone, err
	}
	return w.issueRenewalTx(ctx, tx, sub, next, nil, "admin", renewalIssueAudit, now)
}

// renewWithBalanceTx 动作 B 的采购续费：折算预判 → 复用/新建 pending 单 → 条件扣款 →
// 成功则置 paid + 流水 + 收口 + 发放；失败则订单留 pending + 重算状态。
//
// 锁序（设计 §7.3/§7.5）：**先收口**（cycles→temp）**再扣款**（users），最后才
// INSERT 新周期/新授信行（新行不构成反向锁）。
//
// 第三个返回值是续费提醒的载荷（E3）：**只有「余额不足且本次新建 pending 单」**才非
// nil（复用 pending 的 tick 返回 nil——否则宽限期每个 tick 都发一封）。载荷在事务里
// 只做纯数据装配（plan 名与价格同源、period_end 是原始时刻），收件人由调用方在提交后
// 解析。
func (w *SubscriptionSweepWorker) renewWithBalanceTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, next int, now time.Time) (sweepRenewOutcome, *renewalFailedMail, error) {
	// ① 折算预判（评审 A 的 F3）：`issueTx` 在 `bp < 100` 或折算后为 0 时**不建**周期
	// 行——若先扣款再判，就是「收了钱、这一期什么都没有」（宽限尾段最容易命中：例如
	// 30 天套餐只剩 3 小时）。因此在取单/建单/扣款之前用**同一份** domain 判据
	// （`ProrationBP` + `ShouldSkipCycle`）预判；命中 ⇒ 不建单、不扣款，直接收口为终态。
	//
	// 边界取 `(sub.PeriodEnd, nextBoundary)`：这正是 `issueTx` 对槽号 `next` 会用的
	// `cycleBoundary`（`n == m+1` 分支），不是第二套边界推导（`nextBoundary` 与
	// `renewOne` 的 lag 判据同源，纯函数、无 DB）。
	nextBoundary, err := w.svc.nextBoundary(sub)
	if err != nil {
		return sweepRenewNone, nil, err
	}
	bp := domain.ProrationBP(sub.PeriodEnd, nextBoundary, now, w.svc.subscriptionTolerance())
	if domain.ShouldSkipCycle(bp, sub.Allowance) {
		outcome, err := w.skipProratedCycleTx(ctx, tx, sub, next, bp, now)
		return outcome, nil, err
	}
	// ② 续费价（D6）。最终价 <= 0 ⇒ 本轮跳过（评审 B 的 Low 1）：不建单、不扣款、
	// 不写 `renewal_failed`、不计 Failures。这段每个 tick 都会走到 ⇒ 只记 Debug。
	// 套餐显示名与价格同源（同一个 `GetPlan` 的返回值）⇒ 提醒邮件不需要第二次查询。
	price, planName, err := w.renewalPrice(ctx, sub)
	if err != nil {
		if errors.Is(err, errRenewalPriceSkipped) {
			// 每 tick 都会走到这段 ⇒ 只记 Debug（字段构造由 DebugEnabled 短路；
			// logx 的 nil/零值 logger 本身静默，因此**不要**再写「logger 非空」守卫）。
			if w.log.DebugEnabled() {
				w.log.Debug("subscription sweep: renewal skipped (no payable price)",
					logx.String("lane", "renew"), logx.Int64("subscription_id", sub.ID),
					logx.Int64("plan_id", sub.PlanID), logx.Int64("locked_price_units", sub.Price))
			}
			return sweepRenewNone, nil, nil
		}
		return sweepRenewNone, nil, err
	}
	// 先看有没有既存 pending 单：有则**以其金额为准**复用（不重算价格，F11）。
	// 只复用**本用户**的单（`user_id` 是授权边界：别人的未决单不构成扣本用户余额的授权）。
	ord, err := tx.GetPendingOrderForSlot(ctx, sub.ID, sub.UserID, next, 0)
	if err != nil {
		return sweepRenewNone, nil, err
	}
	newOrder := false
	if ord == nil {
		outTradeNo, err := randomOrderNo(now)
		if err != nil {
			return sweepRenewNone, nil, fmt.Errorf("%w: generate out_trade_no: %w", domain.ErrInternal, err)
		}
		ttl := w.svc.settingIntOr(domain.SettingOrderTTLMinutes, 30)
		if ttl <= 0 {
			ttl = 30
		}
		segment := 0
		ord, err = tx.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: outTradeNo, UserID: sub.UserID,
			Provider: domain.ProviderName("balance"), AccountKey: "",
			Status: domain.OrderStatusPending, CreditMilli: price,
			PayMinor: price / domain.MoneyUnitsPerCent, Currency: "USD",
			RateMicro: 1_000_000, PayType: "balance",
			CreatedAt: now, ExpiresAt: now.Add(time.Duration(ttl) * time.Minute),
			Kind: domain.OrderKindSubscription, SubscriptionID: &sub.ID,
			CycleIndex: &next, Segment: &segment,
		})
		if err != nil {
			// 0024 的槽级唯一（`orders_one_pending_segment`）把「同槽已有一张**别人的**
			// 未决单」变成可预期的 23505：E2 已裁决不复用他人单（授权边界：别人的单不
			// 构成扣本用户余额的授权），而 DB 又不允许同槽第二张 pending ⇒ 这一槽**现在**
			// 建不出本用户的单。
			//
			// 这里**必须**把错误交出去（不能就地吞掉返回 nil）：PG 在语句报 23505 之后
			// 整个事务已中止，继续走到 COMMIT 会以 25P02（`current transaction is
			// aborted`）/ ent 的 "commit unexpectedly resulted in rollback" 报错——那是
			// 500 形态的噪声，不是我们想要的「可预期失败」。所以用哨兵打包后交给
			// `renewOne` 在**事务外**翻译成 Warn + 本轮无事可做（见那里的注释）。
			// `pendingSlotConflictErr` **只**把 23505 打成哨兵：外键/其它 conflict 是真实
			// 失败，必须原样交出去计入 `Failures`（评审 B 的 L8）。
			return sweepRenewNone, nil, pendingSlotConflictErr(sub.ID, next, err)
		}
		newOrder = true
	}
	amount := ord.CreditMilli
	if amount <= 0 {
		// 脏数据（历史 pending 单金额为 0）：不加单、不扣款、不发放。**不**写事件——
		// 它不是"付了钱没发"，只是一张没有金额的单。
		if w.log.DebugEnabled() {
			w.log.Debug("subscription sweep: renewal skipped (pending order has no amount)",
				logx.String("lane", "renew"), logx.Int64("subscription_id", sub.ID),
				logx.Int64("order_id", ord.ID))
		}
		return sweepRenewNone, nil, nil
	}
	// 收口上一期（锁序第一步）——扣款之前必须完成（设计 §7.5 第 3 条）。
	if err := w.closeRenewalCycleTx(ctx, tx, sub); err != nil {
		return sweepRenewNone, nil, err
	}
	balanceAfter, ok, err := tx.DebitUserBalanceIfEnough(ctx, sub.UserID, amount)
	if err != nil {
		return sweepRenewNone, nil, err
	}
	if !ok {
		// 余额不足：订单留 pending（用户可用外部渠道支付），状态按派生规则落
		// grace（`auto_renew && grace_days>0`）或 expired。**不产生负余额**。
		before := sub.Status
		after, err := w.svc.recomputeStatusTx(ctx, tx, sub, now)
		if err != nil {
			return sweepRenewNone, nil, err
		}
		// 终态收口必须留 `expired` 事件（评审 A 的 F2：F 的终止率只读事件表，缺了它
		// 「因余额不足而终止」在报表里等于没发生）。判据是**写前/写后**状态，不是派生
		// 值：只有"本次事务真的把 status 写成 expired"的那一轮才写一条。`grace_days=0`
		// 的订阅下一轮已不在动作 B/C 的候选集里（status 终态），因此恰好一条。
		if before != domain.SubscriptionStatusExpired && after == domain.SubscriptionStatusExpired {
			if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
				domain.SubscriptionEventExpired, domain.SubscriptionActorWorker, 0,
				map[string]any{
					"reason": "insufficient_balance", "order_id": ord.ID,
					"amount_units": amount,
				}); err != nil {
				return sweepRenewNone, nil, err
			}
		}
		var reminder *renewalFailedMail
		if newOrder {
			// `renewal_failed` **只在新建 pending 单时写一次**：复用单的每个 tick 都写
			// 会让事件表被宽限期放大成噪音（spec §1.5）。
			if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
				domain.SubscriptionEventRenewalFailed, domain.SubscriptionActorWorker, 0,
				map[string]any{
					"reason": "insufficient_balance", "order_id": ord.ID,
					"amount_units": amount,
				}); err != nil {
				return sweepRenewNone, nil, err
			}
			// 提醒邮件与 `renewal_failed` 事件**同一判据**（新建 pending 单那一次）：
			// 复用同一张单的后续 tick 既不写事件也不发信，两者不会各自漂移。
			// 收件人留到事务提交后解析（见 `renewalFailedMail` 的注释）。
			reminder = &renewalFailedMail{
				userID:    sub.UserID,
				planName:  planName,
				periodEnd: sub.PeriodEnd,
				graceDays: sub.GraceDays,
				amount:    amount,
			}
		}
		return sweepInsufficient, reminder, nil
	}
	// 成功：置 paid + 余额流水 + 发放（订单回填与结局事件在 `issueRenewalTx` 里）。
	if err := tx.MarkOrderPaidNoCode(ctx, ord.ID, "", nil); err != nil {
		return sweepRenewNone, nil, err
	}
	note := fmt.Sprintf("subscription #%d renewal", sub.ID)
	if err := tx.CreateBalanceLog(ctx, &domain.BalanceLog{
		UserID: sub.UserID, Amount: -amount, BalanceAfter: balanceAfter,
		Source: domain.BalanceSourceSubscriptionCharge, OperatorID: 0, Note: &note,
	}); err != nil {
		return sweepRenewNone, nil, err
	}
	outcome, err := w.issueRenewalTx(ctx, tx, sub, next, ord, "balance", renewalIssueAudit, now)
	// 成功续费不发「失败」提醒（载荷保持 nil）。
	return outcome, nil, err
}

// ---------- 续费/发放的共享原语（评审 B 的 Low 3：三段收口/发放重复） ----------

// closeRenewalCycleTx 收口「当前未收口周期」——续费三条分支的**共用第一段**。
//
// 顺序是设计 §7.5 第 3 条：**先收口（cycles → temp_balances）再扣款（users）**。
// 三条分支（已付单补发 / admin 免单 / 余额扣款）此前各写一遍同样的两句；重复的那份
// 一旦有一处漏掉，扣款就会发生在收口之前（锁序反过来 ⇒ 与 FEFO 的 `temp → users`
// 交叉成 40P01），因此这里只留一份。
func (w *SubscriptionSweepWorker) closeRenewalCycleTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription) error {
	open, err := w.svc.lockOpenCycle(ctx, tx, sub.ID)
	if err != nil {
		return err
	}
	if _, err := w.svc.closeCycleTx(ctx, tx, open, domain.SubscriptionCloseReasonExpire); err != nil {
		return err
	}
	return nil
}

// skipProratedCycleTx 续费槽「折算为 0 ⇒ 不发放」的收口（评审 A 的 F3）。
//
// 语义与 lag 路径一致：**不建单、不扣款**，收口未收口周期 → 关掉**全槽**未决单 →
// `SetCanceledAt`（`canceled_at` + `status='canceled'`）→
// `cycle_skipped(reason=proration_zero)` → `expired(reason=proration_zero)`。
//
// 为什么不用 `recomputeStatusTx`：`grace_days>0` 的派生式会把它留在 `grace`，于是
// 下一个 tick 再次命中、事件被写爆（与 A/B 的 lag 路径同一条理由）。写 `expired` 事件是
// F 终止率的来源（与 lag 路径同款）；行的**存储状态**则由 `terminateSkippedSlotTx` 落
// `canceled`（权益回收，见那里的注释）——「事件词表」与「状态列」是两个面。
func (w *SubscriptionSweepWorker) skipProratedCycleTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, next, bp int, now time.Time) (sweepRenewOutcome, error) {
	if err := w.terminateSkippedSlotTx(ctx, tx, sub, now); err != nil {
		return sweepRenewNone, err
	}
	detail := map[string]any{"reason": "proration_zero", "proration_bp": bp}
	if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
		domain.SubscriptionEventCycleSkipped, domain.SubscriptionActorWorker, 0,
		detail); err != nil {
		return sweepRenewNone, err
	}
	if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
		domain.SubscriptionEventExpired, domain.SubscriptionActorWorker, 0,
		detail); err != nil {
		return sweepRenewNone, err
	}
	return sweepRenewExpired, nil
}

// terminateSkippedSlotTx 「这一槽发不出授信 ⇒ 终止订阅」的统一收口（L9-1/L9-2）：
//
//	收口未收口周期（无周期行时是 no-op）→ 关闭**全槽**未决续费单 → `SetCanceledAt`（终态）
//
// 五个调用点都在本文件：两条 **lag** 路径（`activationLagTx` / `renewalLagTx`）与三条
// **折算不足**入口（`skipProratedCycleTx` 的预判、`issueRenewalTx` 的 `IssueOutcomeSkipped`、
// `activateOne` 的 admin 免单 skipped）——它们共同的语义是「这一槽永远不会发放」。
//
// 三个动作在**同一个事务**里，任何一步失败整体回滚（终止不能只做一半：状态没落终态
// 会让 A/B 每个 tick 重新命中并再写一遍事件，也就是 L9-1 的放大）。
//
// **为什么落 `canceled` + `canceled_at` 而不是只写 `status='expired'`**（权益回收，
// 照 `payment.go` 的「钱已收但发不出」先例）：`domain.EffectiveSubscriptionStatus`
// 只把 `purchase+pending` 当例外，其余行一律按真值五元组派生——`canceled_at IS NULL`
// 时 `grace_days>0` 的行在 `period_end + grace` 之内派生的仍是 **`grace`**，而
// `domain.SubscriptionGrantsEntitlement(grace) == true` ⇒ 「这一期发不出授信就终止」
// 的行照样授组资格与并发 floor（权益没回收）。更糟的是任何付款回调的
// `recomputeStatusTx` 会把派生值（grace/active）写回 `status` 列 ⇒ 行重新落进 A/B 的
// 候选（A：`status NOT IN ('expired','canceled')` 且无周期行；B：`status IN
// ('active','grace')`）⇒ 再终止一次，**每笔付款一对事件**、`/ops` 的 `expired` 重复
// 计数。`SetCanceledAt` 两列成对写（`canceled_at != nil ⇒ 派生状态恒为 canceled`）后：
// 权益立即回收、A/B 候选不再命中、付款回调走既有的「终态 ⇒ 不复活」路径
// （`fulfillSubscriptionTx` 的 ④）。
//
// 存储状态是 `canceled`，而调用方写的**事件**仍是 `expired`（detail 的 `reason` 分属
// 各条路径：`proration_zero` / `activation_lag` / `renewal_lag`）：事件词表表达「这条
// 订阅到此为止」（F 的终止率来源），状态列表达「权益此刻是否算数」。两者不是同一个面，
// 不要为了对齐而改名（改词表 = 改报表口径）。
//
// 调用方负责写自己的结局事件（`cycle_skipped` 由 `issueTx` 写、`late_payment_manual`
// 与 `expired` 由调用方写）：事件词表与 detail 措辞分属各条路径，收在这里会让
// 「谁该写哪条」变成第五种约定。
//
// 为什么不 `recomputeStatusTx`：`grace_days>0` 的派生式会把这一行留在 `grace`，于是
// A/B 每 tick 重新命中、事件被写爆；这里要的是「这一槽没有授信可发 ⇒ 这条订阅到此为止」，
// 而「到此为止」必须用一个**派生式压不住**的终态（`canceled_at`）表达。
func (w *SubscriptionSweepWorker) terminateSkippedSlotTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, now time.Time) error {
	if err := w.closeRenewalCycleTx(ctx, tx, sub); err != nil {
		return err
	}
	// 全槽（`-1, -1`）：落终态之后**任何**槽的未决单都不可能再被发放，按槽关单会漏掉
	// 别的槽（0024 契约步，spec subscription-contract §1.1；语义见
	// `repository.ClosePendingSubscriptionOrders`）。
	if err := tx.ClosePendingSubscriptionOrders(ctx, sub.ID, -1, -1); err != nil {
		return err
	}
	if err := tx.SetCanceledAt(ctx, sub.ID, now); err != nil {
		return err
	}
	sub.CanceledAt = &now
	sub.Status = domain.SubscriptionStatusCanceled
	return nil
}

// renewalIssueMode 决定 `issueRenewalTx` 自己写哪些事件。
type renewalIssueMode int

const (
	// renewalIssueSilent 成功事件由**调用方**写（动作 A 的成功事件是
	// `scheduled_activated` 而不是 `renewed`）；失败面（already/skipped）的审计仍由
	// `issueRenewalTx` 写——那一份映射只有一处。
	renewalIssueSilent renewalIssueMode = iota
	// renewalIssueAudit 成功也写 `renewed`（detail 带 `source`/`order_id`/
	// `charged_units`）——动作 B 的三条分支用它。
	renewalIssueAudit
)

// issueRenewalTx 发放一个续费/首期槽并写**结局事件**（动作 A 的已付单分支 + 动作 B 的
// 三条分支共用；评审 B 的 Low 3）。
//
// 只做四件事：实收价 → 发放 → 订单回填 → 结局事件。收口由 `closeRenewalCycleTx`
// 负责（调用方在其前调用），建单/扣款留在调用方（只有余额分支需要）。
//
// `ord == nil` ⇒ `charged = 0`（admin 免单：不建单、`cycles.price=0`）。
// `sub.Price = charged` 是本仓**唯一**的 A24 写点：`issueTx` 用它写 `cycles.price`
// （实收价），且**不落库** `subscriptions.price`。
//
// 结局 → 事件（**唯一一份**映射，四个调用点不再各写一遍）：
//
//	issued  ⇒ mode=audit: `renewed`；mode=silent: 调用方写自己的成功事件
//	already ⇒ `double_pay`（同槽已有周期行：钱已收/免单，不二次发放，人工处置）
//	skipped ⇒ **终止这一订阅**（L9-1）：关掉**全槽**未决单 + `SetCanceledAt`（`canceled_at`
//	           + `status='canceled'`，权益回收见 `terminateSkippedSlotTx`）+
//	           `late_payment_manual(prorated_to_zero)` + `expired(proration_zero)`。
//	           折算不足的那条 `cycle_skipped(prorated_to_zero)` 已由 `issueTx` 写在
//	           同一事务里 ⇒ 三件事各恰好一次。
//
// 为什么 skipped 必须终止（而不是只留一条人工事件）：`issueTx` 命中折算不足时**不建**
// 周期行、也不改订阅状态 ⇒ 行仍然落在 A/B 的候选集里（A：`status NOT IN
// (expired,canceled)` 且无周期行；B：`status IN (active,grace)`）⇒ 每一个 tick 都再写
// 一遍 `cycle_skipped` + `late_payment_manual`。宽限越长放大的倍数越大，而这一期本来
// 就永远发不出来（它的整周期边界已过或折算不足 1%）。终止（写 `canceled_at`）之后
// A/B 的候选谓词天然排除它，事件因此**只写一次**；已收的钱仍由 `late_payment_manual`
// 留痕供人工处置。
func (w *SubscriptionSweepWorker) issueRenewalTx(
	ctx context.Context, tx repository.TxStore, sub *domain.Subscription, next int,
	ord *domain.Order, source string, mode renewalIssueMode, now time.Time,
) (sweepRenewOutcome, error) {
	charged := int64(0)
	var orderID *int64
	if ord != nil {
		charged = ord.CreditMilli
		orderID = &ord.ID
	}
	sub.Price = charged
	outcome, err := w.svc.issueTx(ctx, tx, sub, next, 0, orderID, charged,
		domain.SubscriptionActorWorker, 0, now)
	if err != nil {
		return sweepRenewNone, err
	}
	// 订单回填位置**统一**在这里（与发放结局无关）：已收的钱对应的订单必须指向本订阅，
	// 人工处置时要能顺着订单找到周期行。`BackfillOrderSubscription` 只在
	// `subscription_id IS NULL` 时写，重放安全。
	if ord != nil {
		if err := tx.BackfillOrderSubscription(ctx, ord.ID, sub.ID); err != nil {
			return sweepRenewNone, err
		}
	}
	switch outcome {
	case IssueOutcomeIssued:
		if mode == renewalIssueSilent {
			return sweepRenewed, nil
		}
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
			domain.SubscriptionEventRenewed, domain.SubscriptionActorWorker, 0,
			renewalEventDetail(source, charged, orderID)); err != nil {
			return sweepRenewNone, err
		}
		return sweepRenewed, nil
	case IssueOutcomeAlready:
		detail := renewalEventDetail("", charged, orderID)
		detail["reason"] = "slot_taken"
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
			domain.SubscriptionEventDoublePay, domain.SubscriptionActorWorker, 0,
			detail); err != nil {
			return sweepRenewNone, err
		}
		return sweepRenewNone, nil
	default: // IssueOutcomeSkipped ⇒ 折算不足/为 0：终止（L9-1）
		if err := w.terminateSkippedSlotTx(ctx, tx, sub, now); err != nil {
			return sweepRenewNone, err
		}
		detail := renewalEventDetail("", charged, orderID)
		detail["reason"] = "prorated_to_zero"
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
			domain.SubscriptionEventLatePaymentManual, domain.SubscriptionActorWorker, 0,
			detail); err != nil {
			return sweepRenewNone, err
		}
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, next,
			domain.SubscriptionEventExpired, domain.SubscriptionActorWorker, 0,
			map[string]any{"reason": "proration_zero"}); err != nil {
			return sweepRenewNone, err
		}
		return sweepRenewExpired, nil
	}
}

// renewalEventDetail 发放结局事件的 detail（只放非敏感值：来源 / 实收 / 订单号）。
func renewalEventDetail(source string, charged int64, orderID *int64) map[string]any {
	detail := map[string]any{"charged_units": charged}
	if source != "" {
		detail["source"] = source
	}
	if orderID != nil {
		detail["order_id"] = *orderID
	}
	return detail
}

// selectSlotPaidOrder 从同槽的**全部**已付单里挑出「属于本用户的最早一张」，并对其余
// 每一张写审计（评审 B 的 Low 2）。
//
// 规则（spec subscription-sweep §4.1 的修订）：
//   - 本用户最早一张 ⇒ 返回给调用方发放（钱已到账，必须发）；
//   - 本用户**多余**的单 ⇒ `double_pay`（同槽重复付款：不二次发放，退款归人工）；
//   - 跨用户单 ⇒ `late_payment_manual(reason=user_mismatch)`：A 的订阅挂着 B 的订单，
//     不得给 B 发授信；但**不得**让它挡住 A 自己那张已付单（只取「最早一张」的旧实现
//     会让 A 的钱永远发不出去、每 tick 只写一条 mismatch）。
//
// `orders` 必须按 `id` 升序（仓储 `ListPaidOrdersForSlot` 的 `ORDER BY id`）：
// 这样「第一张本用户的单」就是本用户最早的付款。
func (w *SubscriptionSweepWorker) selectSlotPaidOrder(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, orders []*domain.Order, slot int, lane string) (*domain.Order, error) {
	var mine *domain.Order
	for _, ord := range orders {
		if ord.UserID != sub.UserID {
			if err := w.mismatchTx(ctx, tx, sub, ord, slot, lane); err != nil {
				return nil, err
			}
			continue
		}
		if mine == nil {
			mine = ord
			continue
		}
		// 同一用户同槽的第二张已付单：只发一次，其余留审计。
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, slot,
			domain.SubscriptionEventDoublePay, domain.SubscriptionActorWorker, 0,
			map[string]any{
				"reason": "duplicate_paid_order", "order_id": ord.ID,
				"charged_units": ord.CreditMilli,
			}); err != nil {
			return nil, err
		}
	}
	return mine, nil
}

// ---------- 动作 C：到期 / 宽限用尽 ----------

// expireOne 在一个订阅事务里执行动作 C（返回是否真的收口为 expired）。
//
// 顺序：锁订阅行 → 事务内复核 → 派生判据确认**此刻就是 expired** → close(open)
// → recomputeStatusTx（落库，同一份判据）→ 事件 `expired`。
//
// 为什么先做一次纯函数派生再收口：`recomputeStatusTx` 会**写**状态；如果行其实还在
// grace（例如另一个实例刚把 `auto_renew` 打开），先收口会把一个仍在宽限的周期
// `settled_at` 打上并把 `unused_amount` 定死（报表快照永久错误）。纯派生判据是同一份
// `domain.EffectiveSubscriptionStatus`，不是第二套逻辑。
func (w *SubscriptionSweepWorker) expireOne(ctx context.Context, subID int64, now time.Time) (bool, error) {
	expired := false
	err := w.subTx(ctx, func(tx repository.TxStore) error {
		expired = false
		sub, err := tx.GetSubscriptionForUpdate(ctx, subID)
		if err != nil {
			return err
		}
		if !sweepExpiryCandidate(sub, now) {
			return nil
		}
		st := domain.EffectiveSubscriptionStatus(sub.Status, sub.Source, sub.StartedAt,
			sub.PeriodEnd, sub.AutoRenew, sub.GraceDays, sub.CanceledAt, now)
		if st != domain.SubscriptionStatusExpired {
			return nil // 仍在 grace/active（竞态）⇒ 留给下一轮
		}
		open, err := w.svc.lockOpenCycle(ctx, tx, sub.ID)
		if err != nil {
			return err
		}
		if _, err := w.svc.closeCycleTx(ctx, tx, open, domain.SubscriptionCloseReasonExpire); err != nil {
			return err
		}
		// 终止收口必须关掉未决单（L9-2）；0024 契约步起关**全槽**（`-1, -1`）：
		// 动作 B 的余额不足分支会在「下一个待发放槽」留 pending 续费单
		// （`nextIssueSlot(cycles)`），升级段与历史槽也可能各有 pending 单；订阅落终态
		// 之后它们**都不会**再被发放 ⇒ 留着就是用户列表里永久的一张「待支付」。
		// 全槽口径同时让这里不再依赖 `ListCycles` 的槽号推导。
		if err := tx.ClosePendingSubscriptionOrders(ctx, sub.ID, -1, -1); err != nil {
			return err
		}
		if _, err := w.svc.recomputeStatusTx(ctx, tx, sub, now); err != nil {
			return err
		}
		reason := "period_end"
		if sub.GraceDays > 0 && sub.AutoRenew {
			reason = "grace_exhausted"
		}
		if err := w.svc.insertEventTx(ctx, tx, sub.ID, -1,
			domain.SubscriptionEventExpired, domain.SubscriptionActorWorker, 0,
			map[string]any{"reason": reason}); err != nil {
			return err
		}
		expired = true
		return nil
	})
	return expired, err
}

// sweepExpiryCandidate 动作 C 的事务内复核（与 repository 的候选谓词同义）。
func sweepExpiryCandidate(sub *domain.Subscription, now time.Time) bool {
	if sub == nil {
		return false
	}
	if sub.CanceledAt != nil || sub.PeriodEnd.After(now) {
		return false
	}
	if sub.Status == domain.SubscriptionStatusExpired {
		return false
	}
	if sub.Source == domain.SubscriptionSourcePurchase && sub.Status == domain.SubscriptionStatusPending {
		return false
	}
	if sub.AutoRenew && now.Before(domain.EffectiveEnd(sub.PeriodEnd, true, sub.GraceDays)) {
		return false
	}
	return true
}

// ---------- 动作 D：弃单 pending 清理 ----------

// cleanupAbandoned 清理该用户的陈旧 purchase-pending 行（D2a 的单条 SQL），并补写
// `checkout_abandoned` 事件（detail 标 `lane=sweep`，M7：不新增动作词）。
//
// 同一条语句还顺带收掉该用户名下「挂在终态订阅上/无订阅的孤儿」未决单（0024 复核轮 F1
// 的 `stale` CTE）：候选集（`ListSweepAbandonedUserIDs`）只挑「有陈旧 purchase-pending
// 行」的用户，所以这里覆盖的是那批用户里同时存在终态遗留单的情形——其余用户由下一次
// checkout 的 ④a 清理收掉。事件只为**被取消的订阅行**写（`stale` 关单不是订阅状态迁移）。
//
// **不锁订阅行**（spec §4.2 的显式豁免）：清理语句是「按 userID 的单条 UPDATE …
// NOT EXISTS」，它自己就是判据的全部，不需要聚合根锁；仍走
// `withSubscriptionWriteRetry`（批量 UPDATE 之间仍可能死锁）。
func (w *SubscriptionSweepWorker) cleanupAbandoned(ctx context.Context, userID int64) (int64, error) {
	var canceled int64
	err := w.subTx(ctx, func(tx repository.TxStore) error {
		canceled = 0
		ids, err := tx.CancelAbandonedPurchasePendings(ctx, userID)
		if err != nil {
			return err
		}
		for _, subID := range ids {
			if err := w.svc.insertEventTx(ctx, tx, subID, -1,
				domain.SubscriptionEventCheckoutAbandoned, domain.SubscriptionActorWorker, 0,
				map[string]any{"lane": "sweep", "reason": "stale_pending_order"}); err != nil {
				return err
			}
		}
		canceled = int64(len(ids))
		return nil
	})
	return canceled, err
}

// mismatchTx 跨用户脏数据的统一处置：**不发放**（A 的订阅挂 B 的订单不得给 B 发授信），
// 只留 `late_payment_manual`（reason=user_mismatch）供人工处置。
//
// `lane` 是调用方所在的动作（`issue` = 动作 A / `renew` = 动作 B）：设计 §12 的日志
// 字段词表里 `lane` 只有 `issue|close|reclaim|renew|upgrade|expire|entitle`，
// 这里不再硬编码 `sweep`（它不在词表里，面板/检索按词表过滤时会漏掉这些告警）。
//
// actor 恒为 worker（本文件是唯一调用方）：此前留着 `actor/actorID` 两个形参，但五个
// 调用点全部传 `(domain.SubscriptionActorWorker, 0)` ⇒ 删掉，避免「看起来可传别的
// actor」的假灵活性（清理见修复轮 4）。
func (w *SubscriptionSweepWorker) mismatchTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, ord *domain.Order, slot int, lane string) error {
	w.warn("subscription sweep: order user does not own the subscription; skipped for manual handling",
		logx.String("lane", lane), logx.Int64("subscription_id", sub.ID),
		logx.Int64("order_id", ord.ID), logx.Int64("order_user_id", ord.UserID),
		logx.Int64("subscription_user_id", sub.UserID))
	return w.svc.insertEventTx(ctx, tx, sub.ID, slot,
		domain.SubscriptionEventLatePaymentManual, domain.SubscriptionActorWorker, 0,
		map[string]any{"reason": "user_mismatch", "order_id": ord.ID})
}

// ---------- 事务载体与失效 ----------

// subTx 在**一个订阅的独立事务**里执行 fn（每订阅一个 `WithTx`；40P01/55P03 有界
// 重试，总尝试 3 次——`withSubscriptionWriteRetry`）。
func (w *SubscriptionSweepWorker) subTx(ctx context.Context, fn func(tx repository.TxStore) error) error {
	if w == nil || w.svc == nil || w.svc.store == nil {
		return fmt.Errorf("subscription sweep worker: not configured (store missing)")
	}
	return w.svc.withSubscriptionWriteRetry(ctx, func() error {
		return w.svc.store.WithTx(ctx, fn)
	})
}

// publishBatch 一个动作批结束后的**合并失效**（changed==0 时什么也不发）。
//
// `inv.Keys()` 让本实例立即用新快照（组资格 / 并发 floor 的输入变了），
// `publish{Users,Keys}` 让其它实例跟上。批内部分订阅失败也照发——成功的那部分已经
// 改了库，漏发会让别的实例继续用陈旧权益。
func (w *SubscriptionSweepWorker) publishBatch(ctx context.Context, changed int64) {
	if changed <= 0 || w == nil || w.svc == nil {
		return
	}
	if w.svc.inv != nil {
		w.svc.inv.Keys()
	}
	w.svc.publish(ctx, notify.Change{Users: true, Keys: true})
}

// ---------- 观测 ----------

// Stats `/ops/workers` 的快照（满足 `handler.StatsProvider`；nil receiver/零值安全）。
func (w *SubscriptionSweepWorker) Stats() any {
	if w == nil {
		return SubscriptionSweepStats{}
	}
	w.statsMu.Lock()
	defer w.statsMu.Unlock()
	return w.stats
}

// Close 等待循环退出（ctx 预算外层给；幂等，未 Start 也安全）。
// 照 `TempReclaimWorker.Close`：有界于停机 ctx 预算，超时 Warn 后返回（可能仍有在途
// SQL——在途事务由 run ctx 取消，下一轮重试）。
func (w *SubscriptionSweepWorker) Close(ctx context.Context) error {
	if w == nil {
		return nil
	}
	if w.started.Load() {
		select {
		case <-w.loopDone:
		case <-ctx.Done():
			w.warn("subscription sweep worker close: loop did not exit in time")
		}
	}
	w.started.Store(false)
	return nil
}

// currentTime 取一次时钟（测试注入 now；零值安全）。
func (w *SubscriptionSweepWorker) currentTime() time.Time {
	if w != nil && w.now != nil {
		return w.now()
	}
	return time.Now()
}

// warn/info 带 nil 守卫的日志（零值 worker 不 panic）。
func (w *SubscriptionSweepWorker) warn(msg string, fields ...logx.Field) {
	if w == nil || w.log == nil {
		return
	}
	w.log.Warn(msg, fields...)
}

func (w *SubscriptionSweepWorker) info(msg string, fields ...logx.Field) {
	if w == nil || w.log == nil {
		return
	}
	w.log.Info(msg, fields...)
}

// warnMetric 指标查询失败的告警（保留旧值；不阻塞动作）。
func (w *SubscriptionSweepWorker) warnMetric(key string, err error) {
	w.warn("subscription sweep: metric query failed; keeping the previous value",
		logx.String("metric", key), logx.Error(err))
}

// sweepIsGone 判断「行在候选查询与本事务之间消失」——不是失败（幂等跳过）。
//
// 只认 `storeerr.ErrNotFound`：`repository.ErrNotFound` 是它的**同名同值别名**
// （`repository/batch.go`），新代码一律 import `storeerr`（`storeerr_alias_gate_test.go`
// 冻结了仍用旧名的文件集合，本文件不在表里）。
func sweepIsGone(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, storeerr.ErrNotFound)
}

// sweepErrorText 把错误文本截到 `subscriptionSweepErrorMaxChars`（/ops 的
// `last_error`：一轮可能有 200 条订阅错误，全量塞进面板会让响应体不可读）。
func sweepErrorText(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) <= subscriptionSweepErrorMaxChars {
		return s
	}
	return s[:subscriptionSweepErrorMaxChars] + "…"
}

// 编译期：sweep worker 满足 worker.Worker（`/ops` 的 StatsProvider 断言在装配点
// `cmd/server` —— 那需要 import handler，不能在 service 里断言，否则成环）。
var _ worker.Worker = (*SubscriptionSweepWorker)(nil)

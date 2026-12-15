// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// temp_reclaim.go 孤儿授信回收 worker（spec temp-grant-reclaim 切片 C，语义来源 =
// 设计 subscription-plans §7.4）：固定周期把「已过期且正额」的
// `temp_balances` 行置 0（`ReclaimExpiredTempBalances`，唯一 SQL 在
// internal/repository/temp_reclaim.go）。
//
// 它**不是**产品语义（到期作废由 FEFO 谓词的 `expires_at > now()` 保证——过期行本来
// 就不可花），而是 **0022 部分索引的规模保险**：索引谓词只有 `amount > 0`，过期正额
// 行留在索引里不提供选择性 ⇒ 只有零化它们，索引规模才 ∝ 在用授信行。
//
// 纪律（改这里前先读 internal/billing/AGENTS.md 的「孤儿授信回收」节）：
//   - 只置 `amount = 0`：不删行、不碰 `amount <= 0`（负额是扣减记录）、不碰
//     `expires_at IS NULL`（永久）、不碰未过期行；**严禁**在此清零用户用量/计数器；
//   - 每轮**循环**调用回收语句直到返回 0（不是一次一批）；单批上限 = 常量 5000、
//     周期 = 常量 10 分钟——两者都是**实现选择**（设计只规定 `LIMIT 5000`），不是
//     配置契约，不读 settings/TOML；
//   - 失败 `Warn` 后**本轮停止**、下一 tick 重试（fail-safe：回收延迟/失败不影响
//     正确性，只影响索引规模）；
//   - `Close` **等 loop 退出**（有界于停机 ctx 预算；照 `OrgFundLoader.Close`——与
//     `retention` 的「不等待」不同，见 AGENTS.md）。
//
// 并发口径是**诚实**的：不要宣称「回收与 FEFO 行集天然不相交」——两条语句各用自己的
// 事务 `now()`，`expires_at ∈ (T_FEFO, T_reclaim]` 的行可被两边同时看到（见 AGENTS.md
// 的完整口径与残余风险）。
//
// 可观测性（§4.2）：`Stats() any` 返回带 json tag 的 `TempReclaimStats`（照
// `FlusherStats` 先例），满足 `handler.StatsProvider` ⇒ 自动进 `/api/admin/ops/workers`。
// **同步义务**：增删改 Stats 字段必须同步 openapi.yaml 的 `WorkerStatus.stats` 字段
// 清单注释 + web/src/locales/{en,zh}.ts 的 `ops.stats.<键>` 叶子 +
// `locales.test.ts` 的 DYNAMIC_SENTINELS（漏了页面显示原始蛇形字段名）。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// TempBalanceReclaimer 回收语句的窄端口（方向固定：实现 → 契约）。
// 生产实现 = `*repository.Repository`（装配点见 cmd/server/wiring_billing.go 的
// 编译期断言）；`billing` 因此仍不 import `internal/repository`。
type TempBalanceReclaimer interface {
	ReclaimExpiredTempBalances(ctx context.Context, batchLimit int) (int64, error)
}

const (
	// defaultTempReclaimInterval 默认周期 = **实现选择**（spec §4.2：<=0 用默认 10min），
	// 不是配置契约（config/settings 里没有这个键；要改周期是另一件事）。
	defaultTempReclaimInterval = 10 * time.Minute
	// defaultTempReclaimBatchLimit 默认单批上限 = **实现选择**（设计 §7.4 的
	// `LIMIT 5000` 参数化后的调用常量）。
	defaultTempReclaimBatchLimit = 5000
)

// TempReclaimConfig 回收 worker 的构造配置。零值合法：Interval <= 0 → 10 分钟，
// BatchLimit <= 0 → 5000（配置 fail-fast 不覆盖这两个代码常量）。
type TempReclaimConfig struct {
	// Interval 周期（两次 sweep 之间的间隔）。
	Interval time.Duration
	// BatchLimit 单次回收语句的行上限（传给 SQL 的 LIMIT $1）。
	BatchLimit int
}

// TempReclaimStats 回收 worker 计数快照（读侧无锁拷贝；写入只在 sweep 串行路径）。
//
// json 键是 /ops/workers 的**消费方契约**（前端 ops.stats.<键> 与 openapi 的字段
// 清单按此对齐）；改名 = 运维语义变更。
type TempReclaimStats struct {
	// Attempts 已执行的 sweep 轮数（含失败轮与被 ctx 取消中断的轮——含在途查询
	// 被 ctx 打断的那一种）。计数一律 int64：openapi 的字段清单与仓内其它计数器
	// 先例（`FlusherStats`/`supplier.ViewLoadStats`）都是 int64。
	Attempts int64 `json:"attempts"`
	// Succeeded 成功的 sweep 轮数（跑到 n == 0 且无错误；被 ctx 取消中断的轮
	// **既不计成功也不计失败**——停机打断不是回收失败）。
	Succeeded int64 `json:"succeeded"`
	// ConsecutiveFailures 连续失败轮数（成功一轮即清零；被取消中断的轮不改它）。
	ConsecutiveFailures int64 `json:"consecutive_failures"`
	// LastReclaimed 最近一轮置 0 的行数（失败/被取消轮也记已回收的那部分）。
	LastReclaimed int64 `json:"last_reclaimed"`
	// TotalReclaimed 进程内累计置 0 的行数（不是持久化事实；重启归零；若一批
	// 服务端已提交而驱动因 ctx 取消报错，本计数会少计那一批——可接受）。
	TotalReclaimed int64 `json:"total_reclaimed"`
	// LastRunUnixMs 最近一轮 sweep 的起点时刻（毫秒）；0 = 从未跑过。
	LastRunUnixMs int64 `json:"last_run_unix_ms"`
	// LastSuccessUnixMs 最近一次成功轮的时刻；0 = 尚未成功过。
	LastSuccessUnixMs int64 `json:"last_success_unix_ms"`
	// LastError 最近一次失败的错误文本（**成功后保留**最后一次失败，便于事后排查；
	// 只含仓储包装错误，不含 SQL/参数）。空 = 从未失败（omitempty）。
	LastError string `json:"last_error,omitempty"`
}

// TempReclaimWorker 孤儿授信回收循环（Name="temp-reclaim"）。
//
// 零值安全：`&TempReclaimWorker{}` 的 Name/Stats/Close 均不 panic（`started` 是
// atomic.Bool 值字段、`statsMu` 是 mutex 值字段；Close 用 `started.Load()` 守卫，
// 照 `OrgFundLoader.Close`）。构造请用 `NewTempReclaimWorker`。
type TempReclaimWorker struct {
	rec        TempBalanceReclaimer
	interval   time.Duration
	batchLimit int
	log        *logx.Logger
	started    atomic.Bool
	loopDone   <-chan struct{}
	// statsMu / stats 回收计数（低频写、读侧拷贝；与 OrgFundLoader 同款，
	// 不用 atomic 多连击避免「成功计数与 last_success 不同帧」的撕裂观测）。
	statsMu sync.Mutex
	stats   TempReclaimStats
}

// NewTempReclaimWorker 构造回收 worker（Interval/BatchLimit <= 0 用默认 10min/5000；
// 配置 fail-fast 不覆盖这两个代码常量）。
func NewTempReclaimWorker(cfg TempReclaimConfig, rec TempBalanceReclaimer, log *logx.Logger) *TempReclaimWorker {
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultTempReclaimInterval
	}
	batchLimit := cfg.BatchLimit
	if batchLimit <= 0 {
		batchLimit = defaultTempReclaimBatchLimit
	}
	return &TempReclaimWorker{
		rec:        rec,
		interval:   interval,
		batchLimit: batchLimit,
		log:        log,
	}
}

// Name worker.Worker 契约（装配期语义名由 workerOrder 的槽名 `tempReclaim` 承担；
// 两者刻意不同：槽名是注册序的格，Name 是运维面/日志的稳定标识）。
func (w *TempReclaimWorker) Name() string { return "temp-reclaim" }

// Start 非阻塞启动回收循环（首轮在循环体内立即执行，不等第一个 tick）。
// `started` 的语义（照 `OrgFundLoader`）：**运行中**重复 Start 返回错误；`Close`
// 复位 `started`（不是一次性 startOnce）⇒ Close 后可再次 Start（新 loop 覆盖
// `loopDone`）。若上一次 Close 是被 ctx 预算截断的，旧 loop 仍可能在途——那是停机
// 路径的已知取舍，不是热重启承诺。
func (w *TempReclaimWorker) Start(ctx context.Context) error {
	if !w.started.CompareAndSwap(false, true) {
		return fmt.Errorf("temp reclaim worker: already started")
	}
	w.loopDone = worker.GoLoop(ctx, w.Name(), w.log, w.loop)
	return nil
}

// loop 周期循环：启动立即跑一轮 sweep，此后每 tick 跑一轮；ctx 取消即退出。
// panic 由 worker.GoLoop 兜底（进程不崩）。
func (w *TempReclaimWorker) loop(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	// 首轮立即执行：启动后第一轮回收不等第一个 tick（与 orgFundLoader 首刷、
	// retention 启动即巡检同款）。
	w.sweep(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.sweep(ctx)
		}
	}
}

// sweep 一轮回收：**循环**调用回收语句直到返回 0（或出错 / ctx 取消）。
//
//   - `err != nil` 且不是 ctx 取消 ⇒ 记失败 + `Warn` 并**结束本轮**（不 panic；
//     下一 tick 重试）；
//   - `n == 0` ⇒ 本轮收敛（设计 §7.4：循环到 affected = 0，不是一次一批）；
//   - ctx 取消（批间 `ctx.Err() != nil`，或**在途查询**被 ctx 打断后驱动报错）⇒
//     退出：本轮按已回收量记账，**既不计成功也不计失败**、不写 `LastError`、
//     不 `Warn`（不设人为批次数上限——`StartAll` 传入的是 run ctx，停机可中断）。
//
// 一轮总量 > 0 时 `Info` 一行（count = 本轮置 0 行数）；失败只 `Warn` 一行。
func (w *TempReclaimWorker) sweep(ctx context.Context) {
	startedAt := time.Now()
	var total int64
	var runErr error
	canceled := false
	for {
		if ctx.Err() != nil {
			canceled = true
			break
		}
		if w.rec == nil {
			// 装配 bug（NewTempReclaimWorker 没拿到 reclaimer）：记失败而不是 panic
			// ——panic 会被 worker.GoLoop 重启成无限循环，运维面也看不到原因。
			runErr = fmt.Errorf("temp reclaim worker: reclaimer not configured")
			break
		}
		n, err := w.rec.ReclaimExpiredTempBalances(ctx, w.batchLimit)
		if err != nil {
			// ctx 打断**在途查询**（停机取消）时驱动会把取消当错误吐出来（仓储侧
			// `%w` 包装，`errors.Is` 可判）：这不是回收失败 ⇒ 按取消记账（不计成功
			// 也不计失败、不写 LastError、不 Warn），否则停机就会在运维面留一次假
			// 故障。其余 `err != nil` 才是真正的回收失败。
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				canceled = true
				break
			}
			runErr = err
			break
		}
		if n == 0 {
			break
		}
		total += n
	}

	w.statsMu.Lock()
	w.stats.Attempts++
	w.stats.LastRunUnixMs = startedAt.UnixMilli()
	w.stats.LastReclaimed = total
	w.stats.TotalReclaimed += total
	switch {
	case runErr != nil:
		w.stats.ConsecutiveFailures++
		w.stats.LastError = runErr.Error()
		w.statsMu.Unlock()
		w.log.Warn("temp reclaim sweep failed; retrying next tick", logx.Error(runErr))
	case canceled:
		// 停机/取消打断的轮：不推进 succeeded / last_success、不清零
		// consecutive_failures、不写 last_error（它不是回收失败）。
		w.statsMu.Unlock()
	default:
		w.stats.Succeeded++
		w.stats.ConsecutiveFailures = 0
		w.stats.LastSuccessUnixMs = time.Now().UnixMilli()
		w.statsMu.Unlock()
		if total > 0 {
			w.log.Info("reclaimed expired temp balances", logx.Int64("count", total))
		}
	}
}

// Stats 回收计数快照（满足 handler.StatsProvider：返回 any 值类型，读侧只拷贝）。
// nil receiver / 零值返回零值结构（零值安全）。
func (w *TempReclaimWorker) Stats() any {
	if w == nil {
		return TempReclaimStats{}
	}
	w.statsMu.Lock()
	defer w.statsMu.Unlock()
	return w.stats
}

// Close 等待循环退出（ctx 预算外层给；幂等，未 Start 也安全）。
// 照 `OrgFundLoader.Close`：有界于 ctx 预算，超时 Warn 后返回（可能仍有在途 SQL）。
func (w *TempReclaimWorker) Close(ctx context.Context) error {
	if w == nil {
		return nil
	}
	if w.started.Load() {
		select {
		case <-w.loopDone:
		case <-ctx.Done():
			w.log.Warn("temp reclaim worker close: loop did not exit in time")
		}
	}
	w.started.Store(false)
	return nil
}

// 编译期：回收 worker 满足 worker.Worker（装配面 byName 的 map[string]worker.Worker
// 也会检查，但把问题钉在实现点上更近）。
var _ worker.Worker = (*TempReclaimWorker)(nil)

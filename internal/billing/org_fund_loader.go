// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// org_fund_loader.go 组织资金域装载 worker（spec 2026-12-12-org-shared-balance
// §10 K6：资金域**独立 goroutine**、独立指针、独立发布）。
//
// 为什么独立于 Flusher 的 refreshT（余额 10s 全量 Reload）：
//   - 既有 Reload 按 spec §10 明确**不得**查 org SQL（它挂在 10s 余额刷新与
//     KindUsers 上，加两条 org 查询就是查询放大）；
//   - 两域发布单元互不阻断：资金域装载失败只 WARN + 保留旧视图，绝不冻结用户
//     余额快照（把 org SQL 塞进 Reload 会让 org 故障阻断余额发布，方向相反）。
//
// 触发：① 10s 周期（钱包/应收/spent 的稳态新鲜度）；② KindMultipliers 失效
// 通路（ReloadMultipliers 末尾 `orgFundKick`：成员开关/额度改动 ≤200ms 生效）；
// ③ 管理面钱包写成功后的显式 kick（service.orgWalletWrite →
// RequestOrgFundReload，AX5：把「充值后 ≤10s 仍 402」收敛到一次装载）；
// ④ 结算车道成功后的 `SetOrg` 定向原地刷新（不等装载）。
//
// Worker 契约照 supplierViewLoader：Start 非阻塞、Close 幂等、panic 由
// worker.GoLoop 兜。周期留模块自管（worker 只管生命周期，见 worker/AGENTS.md）。
//
// 可观测性（AX4，照 supplier.ViewLoadStats 先例）：`Stats()` 暴露
// Attempts/Successes/ConsecutiveFailures/LastError/LastSuccess——资金域装载失败
// 此前只有一行 WARN，运营在 /ops 面看不到「连续失败几轮、上次成功是什么时候」，
// 而「充值了但还是 402」的定位恰好需要这两个事实。

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// OrgFundLoaderStats 资金域装载计数快照（读侧无锁拷贝；写入只在 reload 串行路径）。
type OrgFundLoaderStats struct {
	// Attempts 装载尝试次数（含失败；启动装配期的同步首载不计——它不经本 loop）。
	Attempts uint64
	// Successes 成功次数（两路 SQL 都成功）。
	Successes uint64
	// ConsecutiveFailures 连续失败轮数（成功即清零；稳态失败 = 每 10s 一轮）。
	ConsecutiveFailures uint64
	// LastSuccess 最近一次成功装载时刻（零值 = 从未成功）。
	LastSuccess time.Time
	// LastError 最近一次失败的错误文本（成功后保留最后一次失败，便于事后排查；
	// 只含仓储包装的错误，不含 SQL/参数）。
	LastError string
}

// OrgFundLoader 资金域快照装载循环（Name="billing-org-funds"）。
type OrgFundLoader struct {
	bal      *Balances
	interval time.Duration
	log      *logx.Logger
	started  atomic.Bool
	loopDone <-chan struct{}
	// statsMu / stats 装载计数（低频写、读侧拷贝；不用 atomic 五连击，避免
	// 「成功计数与 last_success 不同帧」的撕裂观测）。
	statsMu sync.Mutex
	stats   OrgFundLoaderStats
}

// NewOrgFundLoader 构造装载器（interval <= 0 时退回 10s：配置 fail-fast 已在
// config 层保证 BalanceRefreshInterval ≥1ms，这里只防测试零值）。
func NewOrgFundLoader(bal *Balances, interval time.Duration, log *logx.Logger) *OrgFundLoader {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	return &OrgFundLoader{bal: bal, interval: interval, log: log}
}

// Name worker.Worker 契约（装配期语义名由 workerOrder 的槽名承担）。
func (l *OrgFundLoader) Name() string { return "billing-org-funds" }

// Start 非阻塞启动装载循环（首载在循环体内立即执行，不等第一个 tick）。
func (l *OrgFundLoader) Start(ctx context.Context) error {
	if !l.started.CompareAndSwap(false, true) {
		return fmt.Errorf("billing org fund loader: already started")
	}
	l.loopDone = worker.GoLoop(ctx, l.Name(), l.log, l.loop)
	return nil
}

func (l *OrgFundLoader) loop(ctx context.Context) {
	t := time.NewTicker(l.interval)
	defer t.Stop()
	// 首载：启动装配期已同步装载过一次（wiring_billing），这里的首刷兜住
	// 「首载失败但 DB 已恢复」的收敛。
	l.reload(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.reload(ctx)
			// 只在周期上补偿失败的政策失效，独立于资金刷新结果；不消费也不产生 kick。
			_ = l.bal.reloadMultipliers(ctx, true)
		case <-l.bal.fundKick:
			l.reload(ctx)
		}
	}
}

// reload 一次装载（失败 fail-safe：ReloadOrgFunds 内部 WARN + 保留旧视图）。
// 计数在这里更新——它是**唯一**调用 ReloadOrgFunds 的稳态路径（启动装配期的
// 同步首载走 wiring，不计入 loop 计数）。
func (l *OrgFundLoader) reload(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	err := l.bal.ReloadOrgFunds(ctx)
	l.statsMu.Lock()
	defer l.statsMu.Unlock()
	l.stats.Attempts++
	if err != nil {
		l.stats.ConsecutiveFailures++
		l.stats.LastError = err.Error()
		return
	}
	l.stats.Successes++
	l.stats.ConsecutiveFailures = 0
	l.stats.LastSuccess = time.Now()
}

// Stats 装载计数快照（读侧只拷贝；供应商视图 loader 的 ViewLoadStats 同款语义）。
func (l *OrgFundLoader) Stats() OrgFundLoaderStats {
	l.statsMu.Lock()
	defer l.statsMu.Unlock()
	return l.stats
}

// Close 等待循环退出（ctx 预算外层给；幂等，未 Start 也安全）。
func (l *OrgFundLoader) Close(ctx context.Context) error {
	if l.started.Load() {
		select {
		case <-l.loopDone:
		case <-ctx.Done():
			l.log.Warn("billing org fund loader close: loop did not exit in time")
		}
	}
	l.started.Store(false)
	return nil
}

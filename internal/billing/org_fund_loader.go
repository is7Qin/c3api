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
// ③ 结算车道成功后是 `SetOrg` 定向原地刷新（不等装载）。
//
// Worker 契约照 supplierViewLoader：Start 非阻塞、Close 幂等、panic 由
// worker.GoLoop 兜。周期留模块自管（worker 只管生命周期，见 worker/AGENTS.md）。

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// OrgFundLoader 资金域快照装载循环（Name="billing-org-funds"）。
type OrgFundLoader struct {
	bal      *Balances
	interval time.Duration
	log      *logx.Logger
	started  atomic.Bool
	loopDone <-chan struct{}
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
		case <-l.bal.fundKick:
			l.reload(ctx)
		}
	}
}

// reload 一次装载（失败 fail-safe：ReloadOrgFunds 内部 WARN + 保留旧视图）。
func (l *OrgFundLoader) reload(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	_ = l.bal.ReloadOrgFunds(ctx)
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

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package supplier

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/supplierport"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// ViewSink 视图发布面（*SupplierSnapshot 实现：单原子指针换入一致视图；失败
// 保留旧视图 fail-safe）。
type ViewSink interface {
	Store(owner map[int64]int64, share map[int64]int, now time.Time)
}

// ViewConfig 视图装载配置。
type ViewConfig struct {
	// Interval 独立 ticker 周期（不借用 billing 的；§6.4）。<=0 ⇒ 兜底 10s。
	Interval time.Duration
	// WarnInterval NotReady 限频 Warn 的最小间隔（ops 可见；<=0 ⇒ 兜底 1m）。
	WarnInterval time.Duration
}

// ViewLoader 供应商视图装载器（§4.3/§4.4/§6.4）：独立 ticker 周期装载 +
// 一次成功 Store（失败保留旧视图）+ NotReady 限频 Warn。LoadOnce 串行化，
// 防慢的旧 Reload 覆盖新结果。
type ViewLoader struct {
	cfg   ViewConfig
	store ViewStore
	sink  ViewSink
	log   *logx.Logger

	loading     chan struct{} // 一次装载独占到发布结束；等待者可按各自的 ctx 退出
	started     atomic.Bool
	lastWarnMs  atomic.Int64
	loadAttempt atomic.Int64
	loadSuccess atomic.Int64
	// obs 视图快照三态观测面（装配期注入一次；Start 之前写、之后只读——见
	// SetObsProvider）。
	obs func(now time.Time) SupplierSnapshotObs
}

// NewViewLoader 构造视图装载器。
func NewViewLoader(cfg ViewConfig, store ViewStore, sink ViewSink, log *logx.Logger) *ViewLoader {
	return &ViewLoader{cfg: cfg, store: store, sink: sink, log: log, loading: make(chan struct{}, 1)}
}

// Name worker.Worker 契约。
func (l *ViewLoader) Name() string { return "supplier-view" }

// Start 启动 ticker（worker.GoLoop 监督契约）。首刷由装配期 LoadOnce 同步完成。
func (l *ViewLoader) Start(ctx context.Context) error {
	if !l.started.CompareAndSwap(false, true) {
		return nil
	}
	worker.GoLoop(ctx, "supplier-view", l.log, l.loop)
	return nil
}

func (l *ViewLoader) loop(ctx context.Context) {
	interval := l.cfg.Interval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.LoadOnce(ctx)
		}
	}
}

// Close 停止 ticker（无内部资源；loop 随 ctx 退出）。
func (l *ViewLoader) Close(ctx context.Context) error { return nil }

// Reload 账号写面与远端去抖共用同一主动预算，包括等待其它装载完成的时间。
func (l *ViewLoader) Reload(ctx context.Context) bool { return l.load(ctx, 3*time.Second) }

// LoadOnce 首刷、重连及每个周期各自沿用首刷的独立预算。
func (l *ViewLoader) LoadOnce(ctx context.Context) bool { return l.load(ctx, 15*time.Second) }

func (l *ViewLoader) load(ctx context.Context, budget time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	l.loadAttempt.Add(1)
	select {
	case l.loading <- struct{}{}:
		defer func() { <-l.loading }()
	case <-ctx.Done():
	}
	// 两个分支可能同时就绪。即使拿到了串行权，也不能带着已取消的 ctx 入库。
	if err := ctx.Err(); err != nil {
		l.warnRateLimited("supplier view load cancelled", logx.Error(err))
		return false
	}
	owner, share, err := l.store.LoadSupplierView(ctx)
	if err == nil {
		err = ctx.Err() // 查询成功也可能已超期，不发布迟到的结果。
	}
	if err != nil {
		l.warnRateLimited("supplier view load failed", logx.Error(err))
		return false
	}
	l.sink.Store(owner, share, time.Now())
	l.loadSuccess.Add(1)
	return true
}

// Stats 装载可观测（ops 面）。
type ViewLoadStats struct {
	Attempts int64 `json:"attempts"`
	Success  int64 `json:"success"`
	// Snapshot 视图快照三态（loaded/revision/last_success_unix_ms/stale_age_ms；
	// §4.4/A13④）。装配侧经 SetObsProvider 注入；未注入 = nil（JSON 省略）。
	// 三态是「功能开了但从未装载成功」的唯一可见痕迹（收益恒零而无人察觉）。
	Snapshot *SupplierSnapshotObs `json:"snapshot,omitempty"`
}

// Stats 返回装载计数 + 视图快照三态（实现 handler.StatsProvider——Name() +
// Stats() any，装配进 /api/admin/ops/workers）。
func (l *ViewLoader) Stats() any {
	st := ViewLoadStats{Attempts: l.loadAttempt.Load(), Success: l.loadSuccess.Load()}
	if l.obs != nil {
		obs := l.obs(time.Now())
		st.Snapshot = &obs
	}
	return st
}

// SetObsProvider 注入视图快照三态观测面（装配期一次，Start 之前；now 注入便于
// 测试）。typed observation（SupplierSnapshotObs），不再经 any 桥接。
func (l *ViewLoader) SetObsProvider(obs func(now time.Time) SupplierSnapshotObs) { l.obs = obs }

func (l *ViewLoader) warnRateLimited(msg string, fields ...logx.Field) {
	if l.log == nil {
		return
	}
	interval := l.cfg.WarnInterval
	if interval <= 0 {
		interval = time.Minute
	}
	now := time.Now().UnixMilli()
	last := l.lastWarnMs.Load()
	if last != 0 && now-last < interval.Milliseconds() {
		return
	}
	if l.lastWarnMs.CompareAndSwap(last, now) {
		l.log.Warn(msg, fields...)
	}
}

// ViewStore 的 canonical 定义在 internal/supplierport（见该包文档）。
type ViewStore = supplierport.ViewStore

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package usage

// retention worker 调度测试：短 ticker + fake PartitionManager 记录调用参数。

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

var errBoom = errors.New("boom")

// fakePartitionManager 各表计数 fake（usage_logs / err_logs / attempt_logs /
// usage_stats / usage_entity_stats / usage_org_group_hourly 各自独立计数——各表
// 独立调度断言：cutoff 独立、失败隔离；三张统计桶共用 StatsRetentionDays 同一循环
// DROP+预建）。
type fakePartitionManager struct {
	mu        sync.Mutex
	drops     []time.Time               // usage_logs cutoff 参数
	nows      []time.Time               // usage_logs ensure 的 now 参数
	ensures   []time.Time               // usage_logs ensure 的 until 参数
	edrops    []time.Time               // err_logs cutoff 参数
	enows     []time.Time               // err_logs ensure 的 now 参数
	eensures  []time.Time               // err_logs ensure 的 until 参数
	adrops    []time.Time               // attempt_logs cutoff 参数（独立保留期）
	anows     []time.Time               // attempt_logs ensure 的 now 参数
	aensures  []time.Time               // attempt_logs ensure 的 until 参数
	sdrops    []time.Time               // usage_stats cutoff 参数
	snows     []time.Time               // usage_stats ensure 的 now 参数
	sensures  []time.Time               // usage_stats ensure 的 until 参数
	esdrops   []time.Time               // usage_entity_stats cutoff 参数（与 usage_stats 同 StatsRetentionDays）
	esnows    []time.Time               // usage_entity_stats ensure 的 now 参数
	esensures []time.Time               // usage_entity_stats ensure 的 until 参数
	ogdrops   []time.Time               // usage_org_group_hourly DROP cutoff 参数（P5 F1 起按天分区，同 StatsRetentionDays）
	ognnows   []time.Time               // usage_org_group_hourly ensure 的 now 参数
	ogensures []time.Time               // usage_org_group_hourly ensure 的 until 参数
	rdeletes  []time.Time               // redemption_uses 批删 cutoff 参数
	rdrops    []time.Time               // routing 观测分区 drops（quality fact / flow fact 同一 cutoff）
	rstateDel []time.Time               // routing_flow_snapshot_state 有界删 cutoff 参数
	rnows     []time.Time               // routing fact ensures
	dropErr   error                     // usage_logs drop 失败注入
	logDrops  int                       // RetireUsageLogPartitions 回传的 Dropped 数
	blocked   []domain.BlockedPartition // RetireUsageLogPartitions 回传的被挡分区（屏障告警断言）
	edropErr  error                     // err_logs drop 失败注入（失败隔离断言）
	adropErr  error                     // attempt_logs drop 失败注入（失败隔离断言）
	sdropErr  error                     // usage_stats drop 失败注入（失败隔离断言）
	esdropErr error                     // usage_entity_stats drop 失败注入（失败隔离断言，与 sdrop 独立）
	ogdropErr error                     // usage_org_group_hourly drop 失败注入（P5 F1 失败隔离断言）
	rdelErr   error                     // redemption_uses 批删失败注入（失败隔离断言）
	ensureErr error

	rpartStats repository.RoutingFactStats // RoutingFactPartitionStats 回传的兜底统计（聚合 + 分表 + 快照行数 + 无名数）
	rpartErr   error                       // RoutingFactPartitionStats 失败注入（失败不覆盖上轮值断言）
	rqdrop     int                         // DropRoutingQualityFactBefore 回传的 DROP 数
	rqdropErr  error                       // quality fact DROP 失败注入（失败轮保留上轮计数断言）
	rfdrop     int                         // DropRoutingFlowFactBefore 回传的 DROP 数
	rfdropErr  error                       // flow fact DROP 失败注入（口径同上）
}

func (f *fakePartitionManager) RetireUsageLogPartitions(ctx context.Context, cutoff time.Time) (domain.UsageLogRetireResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drops = append(f.drops, cutoff)
	return domain.UsageLogRetireResult{Dropped: f.logDrops, Blocked: f.blocked}, f.dropErr
}

func (f *fakePartitionManager) EnsureUsageLogPartitions(ctx context.Context, now, until time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nows = append(f.nows, now)
	f.ensures = append(f.ensures, until)
	return f.ensureErr
}

func (f *fakePartitionManager) DropErrLogPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edrops = append(f.edrops, cutoff)
	return 0, f.edropErr
}

func (f *fakePartitionManager) EnsureErrLogPartitions(ctx context.Context, now, until time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enows = append(f.enows, now)
	f.eensures = append(f.eensures, until)
	return f.ensureErr
}

func (f *fakePartitionManager) DropAttemptLogPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adrops = append(f.adrops, cutoff)
	return 0, f.adropErr
}

func (f *fakePartitionManager) EnsureAttemptLogPartitions(ctx context.Context, now, until time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.anows = append(f.anows, now)
	f.aensures = append(f.aensures, until)
	return f.ensureErr
}

func (f *fakePartitionManager) DropUsageStatsPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sdrops = append(f.sdrops, cutoff)
	return 0, f.sdropErr
}

func (f *fakePartitionManager) EnsureUsageStatsPartitions(ctx context.Context, now, until time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snows = append(f.snows, now)
	f.sensures = append(f.sensures, until)
	return f.ensureErr
}

func (f *fakePartitionManager) DropUsageEntityStatsPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.esdrops = append(f.esdrops, cutoff)
	return 0, f.esdropErr
}

func (f *fakePartitionManager) EnsureUsageEntityStatsPartitions(ctx context.Context, now, until time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.esnows = append(f.esnows, now)
	f.esensures = append(f.esensures, until)
	return f.ensureErr
}

func (f *fakePartitionManager) DeleteRedemptionUsesBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rdeletes = append(f.rdeletes, cutoff)
	return 0, f.rdelErr
}

// DropUsageOrgGroupPartitionsBefore 组织×分组×小时桶（P5 F1 起按天分区）的
// DROP 过期分区：记录 cutoff（与 usage_stats/usage_entity_stats 的 DROP cutoff
// 同源断言面；非分区 + 有界 DELETE 的旧路径已删除——分区表上逐行 DELETE 不是
// O(1) 且不是保留期语义）。
func (f *fakePartitionManager) DropUsageOrgGroupPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ogdrops = append(f.ogdrops, cutoff)
	return 0, f.ogdropErr
}

// EnsureUsageOrgGroupPartitions 组织小时桶的每日分区预建（与两套统计桶同循环）。
func (f *fakePartitionManager) EnsureUsageOrgGroupPartitions(ctx context.Context, now, until time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ognnows = append(f.ognnows, now)
	f.ogensures = append(f.ogensures, until)
	return f.ensureErr
}

func (f *fakePartitionManager) EnsureRoutingFactPartitions(ctx context.Context, now, until time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rnows = append(f.rnows, now)
	return f.ensureErr
}
func (f *fakePartitionManager) DropRoutingQualityFactBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rdrops = append(f.rdrops, cutoff)
	return f.rqdrop, f.rqdropErr
}
func (f *fakePartitionManager) DropRoutingFlowFactBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rdrops = append(f.rdrops, cutoff)
	return f.rfdrop, f.rfdropErr
}
func (f *fakePartitionManager) DeleteRoutingFlowSnapshotStateBefore(ctx context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rstateDel = append(f.rstateDel, cutoff)
	return 0, nil
}
func (f *fakePartitionManager) RoutingFactPartitionStats(ctx context.Context) (repository.RoutingFactStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rpartStats, f.rpartErr
}

func (f *fakePartitionManager) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.drops), len(f.ensures)
}

func (f *fakePartitionManager) errCounts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.edrops), len(f.eensures)
}

func (f *fakePartitionManager) statsCounts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sdrops), len(f.sensures)
}

func (f *fakePartitionManager) entityStatsCounts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.esdrops), len(f.esensures)
}

// orgGroupCounts usage_org_group_hourly 的 drop/ensure 计数（P5 F1 起按天分区，
// 与 usage_stats/usage_entity_stats 同一 StatsRetentionDays 循环）。
func (f *fakePartitionManager) orgGroupCounts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ogdrops), len(f.ogensures)
}

// waitCounts 轮询直到 drops/ensures 达到目标（短 ticker 调度断言）。
//
// 注意它只看 usage_logs 这一对计数。一个 tick 里四张表是**先后**走完的，所以
// “usage_logs 已到 2”不等于“后面几张表也到 2”——要断言后面的表，用
// waitTableCounts。
func waitCounts(t *testing.T, f *fakePartitionManager, wantDrops, wantEnsures int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d, e := f.counts()
		if d >= wantDrops && e >= wantEnsures {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	d, e := f.counts()
	require.Failf(t, "worker did not tick in time", "drops=%d ensures=%d (want %d/%d)", d, e, wantDrops, wantEnsures)
}

// waitTableCounts 轮询直到**指定各表**的 drop/ensure 都到 want 才返回。
//
// 为什么要按表指定、而不是随便等一张：runOnce 在同一个 tick 内依次处理
// usage_logs → err_logs → usage_stats → usage_entity_stats。只等第一张表会读到
// “本轮前几张表已记、后面还没走”的中间态——断言后面几张表的用例于是在 CI 负载下
// 看到 drop=2 / ensure=1（TestRetentionWorkerEntityStatsFailureIsolated 就这么红的）。
//
// 传进来的表必须真的会 drop：StatsRetentionDays<=0 的表不 drop，等它会等成超时。
func waitTableCounts(t *testing.T, want int, tables ...func() (int, int)) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ok := true
		for _, get := range tables {
			d, e := get()
			if d < want || e < want {
				ok = false
				break
			}
		}
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.Failf(t, "worker did not tick in time", "want %d per table", want)
}
func TestRetentionWorkerTicks(t *testing.T) {
	pm := &fakePartitionManager{}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30, ErrLogRetentionDays: 7, StatsRetentionDays: 180, TickerInterval: 20 * time.Millisecond}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))

	// 启动即巡检一次 + 至少 2 个 tick（drop + ensure 每轮都调——两表各自）
	waitCounts(t, pm, 2, 2)
	cancel()
	require.NoError(t, w.Close(ctx))

	pm.mu.Lock()
	defer pm.mu.Unlock()
	// cutoff 语义：usage_logs now - 30 天（日粒度，容忍 ±1 天边界）
	now := time.Now().UTC()
	cut := now.AddDate(0, 0, -30).Truncate(24 * time.Hour)
	got := pm.drops[0].UTC().Truncate(24 * time.Hour)
	require.True(t, cut.Equal(got) || cut.Add(-24*time.Hour).Equal(got) || cut.Add(24*time.Hour).Equal(got),
		"cutoff = now-30d 日粒度，got=%v want≈%v", pm.drops[0], cut)
	// err_logs cutoff 独立：now - 7 天（ErrLogRetentionDays 独立保留期）
	ecut := now.AddDate(0, 0, -7).Truncate(24 * time.Hour)
	egot := pm.edrops[0].UTC().Truncate(24 * time.Hour)
	require.True(t, ecut.Equal(egot) || ecut.Add(-24*time.Hour).Equal(egot) || ecut.Add(24*time.Hour).Equal(egot),
		"err_logs cutoff = now-7d 独立保留期，got=%v want≈%v", pm.edrops[0], ecut)
	require.Len(t, pm.edrops, len(pm.drops), "三表每轮各自 DROP（同一调度循环）")
	// usage_stats cutoff 独立：now - 180 天（StatsRetentionDays 独立长保留）
	scut := now.AddDate(0, 0, -180).Truncate(24 * time.Hour)
	sgot := pm.sdrops[0].UTC().Truncate(24 * time.Hour)
	require.True(t, scut.Equal(sgot) || scut.Add(-24*time.Hour).Equal(sgot) || scut.Add(24*time.Hour).Equal(sgot),
		"usage_stats cutoff = now-180d 独立长保留期，got=%v want≈%v", pm.sdrops[0], scut)
	// usage_entity_stats 共用 StatsRetentionDays：cutoff 同 usage_stats，各自 DROP+预建（同一循环）
	require.Len(t, pm.esdrops, len(pm.sdrops), "usage_entity_stats 与 usage_stats 同 StatsRetentionDays 各自 DROP")
	esgot := pm.esdrops[0].UTC().Truncate(24 * time.Hour)
	require.True(t, scut.Equal(esgot) || scut.Add(-24*time.Hour).Equal(esgot) || scut.Add(24*time.Hour).Equal(esgot),
		"usage_entity_stats cutoff = now-180d 与 usage_stats 共用 StatsRetentionDays，got=%v want≈%v", pm.esdrops[0], scut)
	// usage_org_group_hourly（P5 F1 起按天分区）：同一 StatsRetentionDays DROP 路径
	// （非分区 + 有界 DELETE 的旧方案已删除——按天分区后保留 = O(1) DROP）。
	require.Len(t, pm.ogdrops, len(pm.sdrops), "usage_org_group_hourly 与 usage_stats 同 StatsRetentionDays 各自 DROP 分区")
	oggot := pm.ogdrops[0].UTC().Truncate(24 * time.Hour)
	require.True(t, scut.Equal(oggot) || scut.Add(-24*time.Hour).Equal(oggot) || scut.Add(24*time.Hour).Equal(oggot),
		"usage_org_group_hourly cutoff = now-180d 与 usage_stats 共用 StatsRetentionDays，got=%v want≈%v", pm.ogdrops[0], scut)
	// until 语义：now + 1 天（预建当日/明日分区）
	until := pm.ensures[0]
	require.WithinDuration(t, time.Now().AddDate(0, 0, 1), until, 2*time.Second)
	// now 语义：ensure 的 now = 巡检时刻（与 until 同源，边界
	// 由同一 now 推导）
	require.WithinDuration(t, time.Now(), pm.nows[0], 2*time.Second)
	require.Len(t, pm.eensures, len(pm.ensures), "四表各自预建分区（usage_logs/err_logs/stats/entity）")
	require.Len(t, pm.sensures, len(pm.ensures), "usage_stats 独立预建分区")
	require.Len(t, pm.esensures, len(pm.sensures), "usage_entity_stats 独立预建分区（与 usage_stats 同循环）")
	require.Len(t, pm.ogensures, len(pm.sensures), "usage_org_group_hourly 独立预建分区（F1 起与 stats/entity 同循环）")
	require.WithinDuration(t, time.Now(), pm.snows[0], 2*time.Second)
	require.WithinDuration(t, time.Now(), pm.esnows[0], 2*time.Second)
	require.WithinDuration(t, time.Now(), pm.ognnows[0], 2*time.Second)
}

// TestRetentionWorkerStartsWithImmediateRun 启动即巡检（不等到第一个 tick）。
func TestRetentionWorkerStartsWithImmediateRun(t *testing.T) {
	pm := &fakePartitionManager{}
	w := NewRetention(RetentionConfig{LogRetentionDays: 7, TickerInterval: time.Hour}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	waitCounts(t, pm, 1, 1) // 不等 ticker（1h）即完成一轮
	cancel()
	require.NoError(t, w.Close(ctx))
}

// TestRetentionWorkerZeroRetention SkipsDrop LogRetentionDays<=0 → 不删除，
// 只预建分区（旧 janitorLoop 同语义）；三表独立：usage_logs 0 天不删除、
// err_logs 30 天删除、usage_stats 未配置（0）不删除。
func TestRetentionWorkerZeroRetentionSkipsDrop(t *testing.T) {
	pm := &fakePartitionManager{}
	w := NewRetention(RetentionConfig{LogRetentionDays: 0, ErrLogRetentionDays: 30, TickerInterval: 20 * time.Millisecond}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	waitCounts(t, pm, 0, 2)
	cancel()
	require.NoError(t, w.Close(ctx))
	pm.mu.Lock()
	defer pm.mu.Unlock()
	require.Len(t, pm.drops, 0, "usage_logs 保留天数 0 → 不删除")
	require.NotEmpty(t, pm.edrops, "err_logs 保留天数 30 → 独立删除")
	require.NotEmpty(t, pm.eensures, "err_logs 预建分区")
	require.Empty(t, pm.sdrops, "usage_stats 未配置保留天数 → 不删除")
	require.NotEmpty(t, pm.sensures, "usage_stats 仍预建分区（保留期仅管删除）")
	require.Empty(t, pm.esdrops, "usage_entity_stats 未配置保留天数 → 不删除（与 usage_stats 共用 StatsRetentionDays）")
	require.NotEmpty(t, pm.esensures, "usage_entity_stats 仍预建分区（保留期仅管删除，与 usage_stats 同循环）")
	require.Empty(t, pm.ogdrops, "usage_org_group_hourly 未配置保留天数 → 不 DROP 分区（共用 StatsRetentionDays）")
	require.NotEmpty(t, pm.ogensures, "usage_org_group_hourly 仍预建分区（保留期仅管删除，与 usage_stats 同循环）")
}

// TestRetentionWorkerStatsFailureIsolated 扩展：usage_stats DROP 失败不影响
// 明细两表（四表逐表错误隔离——180 天清理失败不连带 30 天/7 天清理）；
// usage_entity_stats 与 usage_stats 共用 StatsRetentionDays 但各自独立错误隔离——
// stats 失败不影响 entity，反之亦然（同一循环内逐表隔离）。
func TestRetentionWorkerStatsFailureIsolated(t *testing.T) {
	pm := &fakePartitionManager{sdropErr: errBoom}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30, ErrLogRetentionDays: 7, StatsRetentionDays: 180, TickerInterval: 20 * time.Millisecond}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	waitTableCounts(t, 2, pm.counts, pm.errCounts, pm.statsCounts, pm.entityStatsCounts, pm.orgGroupCounts)
	sd, se := pm.statsCounts()
	require.GreaterOrEqual(t, sd, 2, "usage_stats drop 失败仍每轮重试")
	require.GreaterOrEqual(t, se, 2, "usage_stats ensure 不受 drop 失败影响")
	ed, ee := pm.errCounts()
	require.GreaterOrEqual(t, ed, 2, "err_logs 不受 usage_stats 失败影响")
	require.GreaterOrEqual(t, ee, 2)
	esd, ese := pm.entityStatsCounts()
	require.GreaterOrEqual(t, esd, 2, "usage_entity_stats 不受 usage_stats 失败影响（同一 StatsRetentionDays 各自隔离）")
	require.GreaterOrEqual(t, ese, 2)
	cancel()
	require.NoError(t, w.Close(ctx))
}

// TestRetentionWorkerErrLogsFailureIsolated：一表 DROP 失败不影响另一表
// （err_logs drop 失败 → usage_logs 仍正常 drop/ensure，下轮重试各自独立）。
func TestRetentionWorkerErrLogsFailureIsolated(t *testing.T) {
	pm := &fakePartitionManager{edropErr: errBoom}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30, ErrLogRetentionDays: 7, TickerInterval: 20 * time.Millisecond}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	waitTableCounts(t, 2, pm.counts, pm.errCounts)
	ed, ee := pm.errCounts()
	require.GreaterOrEqual(t, ed, 2, "err_logs drop 失败仍每轮重试")
	require.GreaterOrEqual(t, ee, 2, "err_logs ensure 不受 drop 失败影响")
	cancel()
	require.NoError(t, w.Close(ctx))
}

// TestRetentionWorkerAttemptLogCutoffAndIsolation attempt_logs 的独立保留期：
// cutoff = now - AttemptRetentionDays（与 err_logs 同档，但仍是自己的调度段），
// 且它的 DROP 失败不连带其它表（同一轮里后面的表照常跑）。
//
// 直接调 runOnce（同步一轮）：这条语义不需要 ticker，也就不需要等。
func TestRetentionWorkerAttemptLogCutoffAndIsolation(t *testing.T) {
	pm := &fakePartitionManager{adropErr: errBoom}
	w := NewRetention(RetentionConfig{
		LogRetentionDays: 30, ErrLogRetentionDays: 7, AttemptRetentionDays: 2, StatsRetentionDays: 180,
	}, pm, nil)
	w.runOnce()

	pm.mu.Lock()
	defer pm.mu.Unlock()
	require.Len(t, pm.adrops, 1, "attempt_logs drop 每轮一次")
	now := time.Now().UTC()
	cut := now.AddDate(0, 0, -2).Truncate(24 * time.Hour)
	got := pm.adrops[0].UTC().Truncate(24 * time.Hour)
	require.True(t, cut.Equal(got) || cut.Add(-24*time.Hour).Equal(got) || cut.Add(24*time.Hour).Equal(got),
		"cutoff = now-2d（AttemptRetentionDays 独立保留期），got=%v want≈%v", pm.adrops[0], cut)
	require.Len(t, pm.aensures, 1, "预建每轮一次（跨日不重启的实例靠它拿到明日分区）")
	require.Len(t, pm.edrops, 1, "attempt_logs DROP 失败不连带 err_logs")
	require.Len(t, pm.sdrops, 1, "也不连带 usage_stats")

	st := w.Stats().(RetentionWorkerStats)
	require.Zero(t, st.LastDroppedAttemptLogPartitions, "失败轮保留上轮值（0），不写半截数")
	require.Equal(t, 2, st.AttemptRetentionDays, "观测面暴露本部署的 attempt_logs 保留期")
}

// TestRetentionWorkerAttemptLogRetentionZeroSkipsDrop <=0 = 不删除（文档化惯例），
// 但**预建不看保留期**：分区缺失是写入失败，不是保留策略问题。
func TestRetentionWorkerAttemptLogRetentionZeroSkipsDrop(t *testing.T) {
	pm := &fakePartitionManager{}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30, ErrLogRetentionDays: 7}, pm, nil)
	w.runOnce()

	pm.mu.Lock()
	defer pm.mu.Unlock()
	require.Empty(t, pm.adrops, "AttemptRetentionDays<=0 ⇒ 不 DROP attempt_logs 分区")
	require.Len(t, pm.aensures, 1, "预建无条件执行")
}

// TestRetentionWorkerEntityStatsFailureIsolated 四表隔离：usage_entity_stats DROP 失败不影响
// usage_stats 及明细两表（同一 StatsRetentionDays 各自错误隔离——entity 失败不连带 cube）。
func TestRetentionWorkerEntityStatsFailureIsolated(t *testing.T) {
	pm := &fakePartitionManager{esdropErr: errBoom}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30, ErrLogRetentionDays: 7, StatsRetentionDays: 180, TickerInterval: 20 * time.Millisecond}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	waitTableCounts(t, 2, pm.counts, pm.errCounts, pm.statsCounts, pm.entityStatsCounts, pm.orgGroupCounts)
	esd, ese := pm.entityStatsCounts()
	require.GreaterOrEqual(t, esd, 2, "usage_entity_stats drop 失败仍每轮重试")
	require.GreaterOrEqual(t, ese, 2, "usage_entity_stats ensure 不受 drop 失败影响")
	sd, se := pm.statsCounts()
	require.GreaterOrEqual(t, sd, 2, "usage_stats 不受 usage_entity_stats 失败影响")
	require.GreaterOrEqual(t, se, 2)
	cancel()
	require.NoError(t, w.Close(ctx))
}

// TestRetentionWorkerErrorTolerated 单轮失败不中断循环（Warn + 下轮重试）。
func TestRetentionWorkerErrorTolerated(t *testing.T) {
	pm := &fakePartitionManager{dropErr: errBoom, ensureErr: errBoom}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30, TickerInterval: 20 * time.Millisecond}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	waitCounts(t, pm, 2, 2) // 失败后仍继续 tick
	cancel()
	require.NoError(t, w.Close(ctx))
}

// TestRetentionWorkerCloseIdempotent Close 未 Start 也安全 + 重复 Close 幂等
// （worker.Worker 契约）。
func TestRetentionWorkerCloseIdempotent(t *testing.T) {
	pm := &fakePartitionManager{}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30}, pm, nil)
	require.NoError(t, w.Close(context.Background()))
	require.NoError(t, w.Close(context.Background()))
}

// TestRetentionWorkerStartTwiceFails 重复 Start 报错（Recorder 同契约）。
func TestRetentionWorkerStartTwiceFails(t *testing.T) {
	pm := &fakePartitionManager{}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30}, pm, nil)
	ctx := t.Context()
	require.NoError(t, w.Start(ctx))
	require.Error(t, w.Start(ctx))
}

// TestRetentionWorkerDropsOrgGroupPartitions 组织×分组×小时桶（P5，F1 起按天分区）：
// 保留期并入**统计保留期分支**——每轮巡检都 DROP 过期分区 + 预建今明分区，
// cutoff = now − `usage.stats_retention_days`（与 usage_stats/usage_entity_stats 的
// DROP cutoff **同源**——报表窗口上限 max_days 与桶清理水位必须来自同一份配置，K17）。
//
// 判据形态与旧「有界批删」用例的差别是结构性的：旧路径断言的是 DELETE cutoff，
// 新路径断言的是**分区 DROP**（cutoff 语义相同、机制不同）——非分区 + 12 万行/天
// 的删除吞吐在约 50 个满活跃组织处饱和，F1 把它换成 O(1) DROP。
func TestRetentionWorkerDropsOrgGroupPartitions(t *testing.T) {
	pm := &fakePartitionManager{}
	w := NewRetention(RetentionConfig{
		LogRetentionDays: 30, StatsRetentionDays: 180, TickerInterval: 20 * time.Millisecond,
	}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))

	waitTableCounts(t, 2, pm.statsCounts, pm.orgGroupCounts)
	cancel()
	require.NoError(t, w.Close(ctx))

	pm.mu.Lock()
	defer pm.mu.Unlock()
	require.GreaterOrEqual(t, len(pm.ogdrops), 2, "每轮巡检都对组织小时桶 DROP 过期分区")
	require.NotEmpty(t, pm.sdrops, "前提：统计保留期分支真的跑了（否则本用例是空话）")
	// 同源口径：与 usage_stats 的 DROP cutoff 逐值相等（同 now、同天数、同换算）。
	require.Equal(t, pm.sdrops[0], pm.ogdrops[0],
		"usage_org_group_hourly 分区 DROP cutoff 必须与 usage_stats DROP cutoff 同源（stats_retention_days）")
	// 日粒度容忍 ±1 天边界（跨零点巡检）。
	now := time.Now().UTC()
	cut := now.AddDate(0, 0, -180).Truncate(24 * time.Hour)
	got := pm.ogdrops[0].UTC().Truncate(24 * time.Hour)
	require.True(t, cut.Equal(got) || cut.Add(-24*time.Hour).Equal(got) || cut.Add(24*time.Hour).Equal(got),
		"usage_org_group_hourly cutoff = now-180d，got=%v want≈%v", pm.ogdrops[0], cut)
	// 预建同循环：每轮 DROP 之后都预建今明两天分区（跨日不重启的实例靠它拿明日分区）。
	require.Len(t, pm.ogensures, len(pm.ogdrops), "usage_org_group_hourly 每轮 DROP 后都预建分区")
	require.WithinDuration(t, time.Now().AddDate(0, 0, 1), pm.ogensures[0], 2*time.Second)
}

// TestRetentionWorkerOrgGroupDropFailureIsolated：组织小时桶分区 DROP 失败**只**
// 影响它自己的计数/日志，不连带两套统计分区 DROP 与 redemption_uses 批删。
func TestRetentionWorkerOrgGroupDropFailureIsolated(t *testing.T) {
	pm := &fakePartitionManager{ogdropErr: errBoom}
	w := NewRetention(RetentionConfig{
		LogRetentionDays: 30, ErrLogRetentionDays: 7, StatsRetentionDays: 180,
		TickerInterval: 20 * time.Millisecond,
	}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	waitCounts(t, pm, 2, 2)
	cancel()
	require.NoError(t, w.Close(ctx))

	pm.mu.Lock()
	defer pm.mu.Unlock()
	require.GreaterOrEqual(t, len(pm.ogdrops), 2, "分区 DROP 失败仍每轮重试")
	require.NotEmpty(t, pm.sdrops, "usage_stats DROP 不受组织小时桶分区 DROP 失败影响")
	require.NotEmpty(t, pm.esdrops, "usage_entity_stats DROP 不受组织小时桶分区 DROP 失败影响")
	require.NotEmpty(t, pm.rdeletes, "redemption_uses 批删不受组织小时桶分区 DROP 失败影响")
}

// TestRetentionWorkerDeletesRedemptionUses：redemption_uses 批删并入周期
// 任务——每轮巡检都调 DeleteRedemptionUsesBefore，cutoff = now - 90 天（TTL
// 定死，非配置项）。
func TestRetentionWorkerDeletesRedemptionUses(t *testing.T) {
	pm := &fakePartitionManager{}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30, TickerInterval: 20 * time.Millisecond}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pm.mu.Lock()
		n := len(pm.rdeletes)
		pm.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	require.NoError(t, w.Close(ctx))

	pm.mu.Lock()
	defer pm.mu.Unlock()
	require.GreaterOrEqual(t, len(pm.rdeletes), 2, "每轮巡检都执行 redemption_uses 批删")
	// cutoff 语义：now - 90 天（日粒度，容忍 ±1 天边界）
	now := time.Now().UTC()
	cut := now.AddDate(0, 0, -redemptionUseRetentionDays).Truncate(24 * time.Hour)
	got := pm.rdeletes[0].UTC().Truncate(24 * time.Hour)
	require.True(t, cut.Equal(got) || cut.Add(-24*time.Hour).Equal(got) || cut.Add(24*time.Hour).Equal(got),
		"redemption_uses cutoff = now-90d（TTL 定死），got=%v want≈%v", pm.rdeletes[0], cut)
}

// TestRetentionWorkerRedemptionDeleteFailureIsolated：批删失败不连带分区
// 三表（逐表错误隔离同语义），下轮重试。
func TestRetentionWorkerRedemptionDeleteFailureIsolated(t *testing.T) {
	pm := &fakePartitionManager{rdelErr: errBoom}
	w := NewRetention(RetentionConfig{LogRetentionDays: 30, ErrLogRetentionDays: 7, StatsRetentionDays: 180, TickerInterval: 20 * time.Millisecond}, pm, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	waitCounts(t, pm, 2, 2) // 分区三表 drop/ensure 不受批删失败影响
	cancel()
	require.NoError(t, w.Close(ctx))

	pm.mu.Lock()
	defer pm.mu.Unlock()
	require.GreaterOrEqual(t, len(pm.rdeletes), 2, "批删失败仍每轮重试")
	require.Len(t, pm.edrops, len(pm.drops), "err_logs 不受 redemption_uses 批删失败影响")
	require.Len(t, pm.sdrops, len(pm.drops), "usage_stats 不受 redemption_uses 批删失败影响")
	require.Len(t, pm.esdrops, len(pm.drops), "usage_entity_stats 不受 redemption_uses 批删失败影响（同一循环）")
	require.Len(t, pm.ogdrops, len(pm.drops), "usage_org_group_hourly 不受 redemption_uses 批删失败影响（同一循环）")
}

// TestRetentionRoutingPartitionBackstop 保留期兜底（spec §6 / 判据 A17）：路由两张
// 事实表的分区概况必须进观测面，且最老分区早于观测保留 cutoff 时告警。
//
// 为什么这是必要的：事实表的有界性完全依赖于本 worker 在跑（与已下线的重算机械
// 是同一种依赖形状）。worker 停摆或 DROP 持续失败时分区会**静默**无界增长——没有这个
// 观测面，磁盘会被填满而任何指标都不动。正常巡检下「最老分区早于 cutoff」不可能发生，
// 一旦出现就是该失效的直接信号。
func TestRetentionRoutingPartitionBackstop(t *testing.T) {
	// 情形 1：最老分区在 cutoff 内 → 记录观测值，不告警。分表值各自归位，聚合
	// = 两表之和、最老 = 两表最老。
	oldestIn := domain.RoutingObservationCutoff(time.Now(), 7).Add(24 * time.Hour)
	oldestFlow := oldestIn.Add(48 * time.Hour)
	logger, out := newTestErrLogLogger(t)
	pm := &fakePartitionManager{
		rpartStats: repository.RoutingFactStats{
			Count: 12, Oldest: oldestIn,
			QualityCount: 5, QualityOldest: oldestIn,
			FlowCount: 7, FlowOldest: oldestFlow,
			SnapshotRows: 3,
		},
		rqdrop: 2, rfdrop: 1,
	}
	w := NewRetention(RetentionConfig{RoutingObservationRetentionDays: 7}, pm, logger)
	w.runOnce()
	st := w.Stats().(RetentionWorkerStats)
	require.Equal(t, int64(12), st.PartitionCount, "分区数进观测面")
	require.Equal(t, oldestIn.UnixMilli(), st.OldestPartitionUnixMs, "最老分区时刻进观测面")
	require.Equal(t, int64(5), st.QualityPartitionCount, "quality 分区数各自归位")
	require.Equal(t, oldestIn.UnixMilli(), st.QualityOldestPartitionUnixMs)
	require.Equal(t, int64(7), st.FlowPartitionCount, "flow 分区数各自归位")
	require.Equal(t, oldestFlow.UnixMilli(), st.FlowOldestPartitionUnixMs)
	require.Equal(t, int64(3), st.SnapshotStateRows, "快照交接状态行数进观测面")
	require.Zero(t, st.UndatedPartitionCount, "无名分区 = 0")
	require.False(t, st.PartitionStatsStale, "成功轮不置 stale")
	require.Equal(t, int64(2), st.LastDroppedRoutingQualityParts, "quality DROP 计数进观测面")
	require.Equal(t, int64(1), st.LastDroppedRoutingFlowParts, "flow DROP 计数进观测面")
	require.Equal(t, 7, st.RoutingObservationRetentionDays, "cutoff 解释口径随 stats 下发")
	require.NoError(t, logger.Sync())
	b, err := os.ReadFile(out)
	require.NoError(t, err)
	require.NotContains(t, string(b), "older than the observation cutoff", "cutoff 内不得告警")

	// 情形 2：最老分区早于 cutoff → 告警触发（分区 DROP 未生效的兜底信号）。
	logger2, out2 := newTestErrLogLogger(t)
	pm2 := &fakePartitionManager{rpartStats: repository.RoutingFactStats{
		Count: 99, Oldest: domain.RoutingObservationCutoff(time.Now(), 7).Add(-48 * time.Hour),
		QualityCount: 99, QualityOldest: domain.RoutingObservationCutoff(time.Now(), 7).Add(-48 * time.Hour),
	}}
	w2 := NewRetention(RetentionConfig{RoutingObservationRetentionDays: 7}, pm2, logger2)
	w2.runOnce()
	require.Equal(t, int64(99), w2.Stats().(RetentionWorkerStats).PartitionCount)
	require.NoError(t, logger2.Sync())
	b2, err := os.ReadFile(out2)
	require.NoError(t, err)
	require.Contains(t, string(b2), "older than the observation cutoff",
		"最老分区早于 cutoff 必须告警——否则分区无界增长无声发生")

	// 情形 3：无分区 → oldest 记 0。零值 time 的 UnixMilli 是巨大负数，必须归 0，
	// 否则运维会看到公元 1 年的「最老分区」。
	pm3 := &fakePartitionManager{}
	w3 := NewRetention(RetentionConfig{RoutingObservationRetentionDays: 7}, pm3, nil)
	w3.runOnce()
	st3 := w3.Stats().(RetentionWorkerStats)
	require.Zero(t, st3.OldestPartitionUnixMs, "无分区 = 0")
	require.Zero(t, st3.QualityOldestPartitionUnixMs, "分表零值同样归 0")
	require.Zero(t, st3.FlowOldestPartitionUnixMs, "分表零值同样归 0")

	// 情形 4：查询失败 → 保留上轮值（与 lastDrop* 同观测纪律），但置 stale 标记；
	// lastPatrol 仍推进。成功轮回明后 stale 归 false。
	pm4 := &fakePartitionManager{rpartStats: repository.RoutingFactStats{
		Count: 7, Oldest: domain.RoutingObservationCutoff(time.Now(), 7).Add(time.Hour),
		QualityCount: 4, QualityOldest: domain.RoutingObservationCutoff(time.Now(), 7).Add(time.Hour),
		FlowCount: 3, FlowOldest: domain.RoutingObservationCutoff(time.Now(), 7).Add(2 * time.Hour),
		SnapshotRows: 1,
	}}
	w4 := NewRetention(RetentionConfig{RoutingObservationRetentionDays: 7}, pm4, nil)
	w4.runOnce()
	require.Equal(t, int64(7), w4.Stats().(RetentionWorkerStats).PartitionCount)
	require.False(t, w4.Stats().(RetentionWorkerStats).PartitionStatsStale)
	pm4.rpartErr = errors.New("stats boom")
	before := w4.Stats().(RetentionWorkerStats).LastPatrolUnixMs
	w4.runOnce()
	st4 := w4.Stats().(RetentionWorkerStats)
	require.Equal(t, int64(7), st4.PartitionCount, "失败轮保留上轮值")
	require.Equal(t, int64(1), st4.SnapshotStateRows, "失败轮快照行数同样保留上轮值")
	require.True(t, st4.PartitionStatsStale, "失败轮必须置 stale——否则旧数被当新鲜数呈现")
	require.NotZero(t, st4.LastPatrolUnixMs, "失败轮 lastPatrol 仍推进")
	require.GreaterOrEqual(t, st4.LastPatrolUnixMs, before, "lastPatrol 单调推进")
	pm4.rpartErr = nil
	w4.runOnce()
	require.False(t, w4.Stats().(RetentionWorkerStats).PartitionStatsStale, "成功轮回明后 stale 归位")

	// 情形 5：分表分歧——quality 表更老（DROP 失败侧），flow 表健康。聚合只显最老，
	// 分表值才指出故障表。
	divergedOld := domain.RoutingObservationCutoff(time.Now(), 7).Add(-72 * time.Hour)
	healthyOld := domain.RoutingObservationCutoff(time.Now(), 7).Add(24 * time.Hour)
	pm5 := &fakePartitionManager{rpartStats: repository.RoutingFactStats{
		Count: 10, Oldest: divergedOld,
		QualityCount: 6, QualityOldest: divergedOld,
		FlowCount: 4, FlowOldest: healthyOld,
	}}
	w5 := NewRetention(RetentionConfig{RoutingObservationRetentionDays: 7}, pm5, nil)
	w5.runOnce()
	st5 := w5.Stats().(RetentionWorkerStats)
	require.Equal(t, int64(10), st5.PartitionCount, "聚合仍是两表之和（告警口径不变）")
	require.Equal(t, divergedOld.UnixMilli(), st5.OldestPartitionUnixMs, "聚合最老 = 更老一侧")
	require.Equal(t, divergedOld.UnixMilli(), st5.QualityOldestPartitionUnixMs, "故障表（quality）最老早于 cutoff")
	require.Equal(t, healthyOld.UnixMilli(), st5.FlowOldestPartitionUnixMs, "健康表（flow）最老在 cutoff 内")

	// 情形 6：路由 DROP 失败 → 保留上轮计数（与 lastDrop* 同纪律）；另一表成功值
	// 不受影响（逐表错误隔离）。
	pm6 := &fakePartitionManager{rqdrop: 3, rfdrop: 2}
	w6 := NewRetention(RetentionConfig{RoutingObservationRetentionDays: 7}, pm6, nil)
	w6.runOnce()
	st6 := w6.Stats().(RetentionWorkerStats)
	require.Equal(t, int64(3), st6.LastDroppedRoutingQualityParts)
	require.Equal(t, int64(2), st6.LastDroppedRoutingFlowParts)
	pm6.rqdropErr = errors.New("drop quality boom")
	pm6.rfdrop = 5
	w6.runOnce()
	st6 = w6.Stats().(RetentionWorkerStats)
	require.Equal(t, int64(3), st6.LastDroppedRoutingQualityParts, "失败表保留上轮计数——否则失败与无过期分区不可区分")
	require.Equal(t, int64(5), st6.LastDroppedRoutingFlowParts, "成功表照常更新（逐表隔离）")
}

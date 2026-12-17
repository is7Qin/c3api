// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 订阅 sweep worker 的**非 PG** 用例（spec subscription-sweep §8 E2-10 的 worker 面）：
// 生命周期（重复 Start / Close 等 loop / 零值安全）、**动态间隔重臂**、单趟有界、
// 每批一次失效、事务内复核判据、指标失败保留旧值。真库行为在
// `subscription_sweep_pg_test.go`（E2-1..E2-8）。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/pkg/logx"
)

// sweepUnitStore 候选集/指标替身：每轮按调用序返回脚本化的候选（用尽后返回空）。
type sweepUnitStore struct {
	mu         sync.Mutex
	calls      map[string]int
	activation [][]int64
	renewal    [][]int64
	renewalErr error
	expiry     [][]int64
	abandoned  [][]int64
	metricErr  error
	// 事件保留期清理（spec 切片 F §4.3）：cutoff/batch 记录 + 可注入删除行数/错误。
	pruneCalls   int
	pruneCutoffs []time.Time
	pruneBatches []int
	pruned       int64
	pruneErr     error
}

func newSweepUnitStore() *sweepUnitStore {
	return &sweepUnitStore{calls: map[string]int{}}
}

func (s *sweepUnitStore) callCount(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[name]
}

func (s *sweepUnitStore) next(name string, script *[][]int64) []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[name]++
	if len(*script) == 0 {
		return nil
	}
	out := (*script)[0]
	*script = (*script)[1:]
	return out
}

func (s *sweepUnitStore) ListSweepActivationIDs(context.Context, time.Time, int) ([]int64, error) {
	return s.next("activation", &s.activation), nil
}

func (s *sweepUnitStore) ListSweepRenewals(context.Context, time.Time, int, repository.SweepRenewalKey) ([]repository.SweepRenewalKey, error) {
	ids := s.next("renewal", &s.renewal)
	keys := make([]repository.SweepRenewalKey, len(ids))
	for i, id := range ids {
		keys[i].ID = id
	}
	return keys, s.renewalErr
}

func (s *sweepUnitStore) ListSweepExpiryIDs(context.Context, time.Time, int) ([]int64, error) {
	return s.next("expiry", &s.expiry), nil
}

func (s *sweepUnitStore) ListSweepAbandonedUserIDs(context.Context, time.Time, int) ([]int64, error) {
	return s.next("abandoned", &s.abandoned), nil
}

func (s *sweepUnitStore) SubscriptionIssueLagSeconds(context.Context, time.Time) (int64, error) {
	return 0, s.metricErr
}
func (s *sweepUnitStore) ReclaimBacklogRows(context.Context) (int64, error) { return 0, s.metricErr }
func (s *sweepUnitStore) RenewalPendingOrderCount(context.Context) (int64, error) {
	return 0, s.metricErr
}
func (s *sweepUnitStore) WalletCreditAgeSeconds(context.Context, time.Time) (int64, error) {
	return 0, s.metricErr
}

// PruneSubscriptionEvents 事件保留期清理的替身：记录 cutoff/batch，返回注入的行数。
func (s *sweepUnitStore) PruneSubscriptionEvents(_ context.Context, cutoff time.Time, batch int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneCalls++
	s.pruneCutoffs = append(s.pruneCutoffs, cutoff)
	s.pruneBatches = append(s.pruneBatches, batch)
	if s.pruneErr != nil {
		return 0, s.pruneErr
	}
	return s.pruned, nil
}

// pruneSnapshot 读一次清理调用记录（并发安全；轮循环单线程写，读侧可能在测试 goroutine）。
func (s *sweepUnitStore) pruneSnapshot() (calls int, cutoffs []time.Time, batches []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneCalls, append([]time.Time(nil), s.pruneCutoffs...), append([]int(nil), s.pruneBatches...)
}

// sweepTestService 造「fakeStore + settings 快照」的最小 Service（sweep 只读
// settings 的间隔/TTL 与事务载体；inv 用记录器断言失效）。
func sweepTestService(t *testing.T, intervalSeconds string) (*Service, *fakeStore, *invRecorder) {
	t.Helper()
	ctx := context.Background()
	fs := newFakeStore()
	if intervalSeconds != "" {
		_, err := fs.SetSetting(ctx, domain.SettingSubscriptionSweepIntervalSeconds,
			domain.SettingTypeNumber, intervalSeconds)
		require.NoError(t, err)
	}
	snap := settingssnap.New(fs, nil)
	require.NoError(t, snap.Load(ctx))
	inv := &invRecorder{}
	return &Service{store: fs, inv: inv, settings: snap}, fs, inv
}

func sweepTestLogger(t *testing.T) *logx.Logger {
	t.Helper()
	log, err := logx.New("error", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })
	return log
}

// newWarnFileLogger 造一个 warn 级**文件** logger 并返回 (logger, 文件路径)。
//
// 为什么需要它：0024 之后「同槽已有一张别人的未决单」是**可预期失败**——它不计
// `Failures`（见 `renewWithBalanceTx` 的注释），所以日志是这件事唯一的可观测证据；
// 用 `logx.New("warn", path)` 才能把那条 Warn 读回来断言（照 `internal/billing`
// 的 `newTestLogger` 先例）。
func newWarnFileLogger(t *testing.T) (*logx.Logger, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "sweep-warn-log-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "out.json")
	log, err := logx.New("warn", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })
	return log, path
}

// TestSubscriptionSweepWorkerZeroValue 零值安全（spec §1.2 / E2-10）：Name/Stats/Close
// 不 panic，Start 拒绝启动（空转循环会让 /ops 撒谎）。
func TestSubscriptionSweepWorkerZeroValue(t *testing.T) {
	var w SubscriptionSweepWorker
	require.Equal(t, "subscription-sweep", w.Name())
	require.IsType(t, SubscriptionSweepStats{}, w.Stats())
	require.NoError(t, w.Close(context.Background()))
	require.Error(t, w.Start(context.Background()), "未配置的 worker 必须拒绝启动")
	_, err := w.SweepOnce(context.Background(), time.Now().UTC())
	require.Error(t, err)
}

// TestSubscriptionSweepWorkerLifecycle 重复 Start 报错 + Close 等 loop 退出 +
// Stats 累计（E2-10）。
func TestSubscriptionSweepWorkerLifecycle(t *testing.T) {
	svc, _, _ := sweepTestService(t, "60")
	store := newSweepUnitStore()
	w := NewSubscriptionSweepWorker(svc, store, sweepTestLogger(t))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, w.Start(ctx))
	require.Error(t, w.Start(ctx), "运行中重复 Start 必须报错")

	// 首个候选查询不代表整轮成功；等记账完成再停机。
	require.Eventually(t, func() bool { return w.Stats().(SubscriptionSweepStats).Runs >= 1 },
		time.Second, time.Millisecond, "首轮必须立即执行（不等第一个 tick）")
	require.GreaterOrEqual(t, store.callCount("activation"), 1)
	cancel()
	require.NoError(t, w.Close(context.Background()), "Close 必须等 loop 退出且可重复调用")

	stats := w.Stats().(SubscriptionSweepStats)
	require.GreaterOrEqual(t, stats.Runs, int64(1))
	require.NotZero(t, stats.LastSuccessUnixMs, "整轮无错必须推进 last_success")

	// Close 复位 started ⇒ 可再次 Start（照 TempReclaimWorker 语义）。
	ctx2, cancel2 := context.WithCancel(context.Background())
	t.Cleanup(cancel2)
	require.NoError(t, w.Start(ctx2), "Close 之后允许再次 Start")
	cancel2()
	require.NoError(t, w.Close(context.Background()))
}

// TestSubscriptionSweepWorkerDynamicInterval 每轮结束按 settings **现读**间隔重臂
// timer（spec §1.2；照 pricing/worker.go 的 cronLoop）。
func TestSubscriptionSweepWorkerDynamicInterval(t *testing.T) {
	t.Run("默认 60s", func(t *testing.T) {
		svc, _, _ := sweepTestService(t, "")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		require.Equal(t, 60*time.Second, w.interval())
	})

	t.Run("设置值生效且每轮重臂", func(t *testing.T) {
		svc, fs, _ := sweepTestService(t, "60")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))

		var delays []time.Duration
		stop := errors.New("stop")
		w.wait = func(ctx context.Context, d time.Duration) error {
			delays = append(delays, d)
			if len(delays) == 1 {
				// 第一轮之后改设置：下一轮重臂必须看到新值（无热加载通道 ⇒ 下一轮生效）。
				if _, err := fs.SetSetting(context.Background(),
					domain.SettingSubscriptionSweepIntervalSeconds,
					domain.SettingTypeNumber, "15"); err != nil {
					return err
				}
				return svc.settings.Load(context.Background())
			}
			return stop
		}
		require.NoError(t, w.Start(context.Background()))
		<-w.loopDone
		require.Equal(t, []time.Duration{60 * time.Second, 15 * time.Second}, delays)
	})

	t.Run("低于下限夹到 10s", func(t *testing.T) {
		svc, _, _ := sweepTestService(t, "3")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		require.Equal(t, 10*time.Second, w.interval(),
			"库里出现低于 settings Min 的脏值时必须夹到 10s（否则退化成忙等）")
	})
}

// TestSweepOnceBoundedSinglePass 每动作只查一次候选集（**不循环到 0**，spec §1.3）。
func TestSweepOnceBoundedSinglePass(t *testing.T) {
	svc, _, _ := sweepTestService(t, "")
	ids := make([]int64, subscriptionSweepBatchLimit)
	for i := range ids {
		ids[i] = int64(1000 + i)
	}
	store := newSweepUnitStore()
	store.activation = [][]int64{ids} // 满批：必须仍然只查一次
	store.renewal = [][]int64{ids, nil, {ids[0]}}
	w := NewSubscriptionSweepWorker(svc, store, sweepTestLogger(t))

	now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	res, err := w.SweepOnce(t.Context(), now)
	require.NoError(t, err, "候选行在事务里消失不是失败（幂等跳过）")
	require.Zero(t, res.Failures)
	require.Zero(t, res.Activated)
	for _, name := range []string{"activation", "renewal", "expiry", "abandoned"} {
		require.Equal(t, 1, store.callCount(name), "%s 单趟有界：满批也只查一次", name)
	}
	require.Equal(t, ids[len(ids)-1], w.renewAfter.ID, "事务跳过也按扫描键推进")
	store.renewalErr = errors.New("scan failed")
	res, err = w.SweepOnce(t.Context(), now)
	require.ErrorIs(t, err, store.renewalErr)
	require.EqualValues(t, 1, res.Failures)
	require.Equal(t, ids[len(ids)-1], w.renewAfter.ID, "扫描失败不改变游标")
	store.renewalErr = nil
	_, err = w.SweepOnce(t.Context(), now)
	require.NoError(t, err)
	require.Zero(t, w.renewAfter, "短批后重新从 active 队首开始")

	before := store.callCount("activation")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res, err = w.SweepOnce(ctx, now)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, res)
	require.Equal(t, before, store.callCount("activation"), "已取消的轮不再查候选集")
}

// TestSweepPublishBatch 每批**合并**一次失效（changed==0 时什么也不发）。
func TestSweepPublishBatch(t *testing.T) {
	svc, _, inv := sweepTestService(t, "")
	pr := &pubRecorder{}
	svc.pub = pr
	w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))

	w.publishBatch(context.Background(), 0)
	require.Zero(t, pr.total(), "没有变更不得 publish")
	require.Empty(t, inv.calls, "没有变更不得失效")

	w.publishBatch(context.Background(), 3)
	require.Equal(t, 1, pr.total(), "一批只 publish 一次（不每订阅一次）")
	require.Len(t, inv.calls, 1, "一批只 inv.Keys() 一次")
	require.Equal(t, "keys", inv.calls[0].kind)
	ch := pr.last()
	require.True(t, ch.Users && ch.Keys, "订阅写路径必须同时置 Users 与 Keys 位")
}

// TestSweepCandidatePredicates 事务内复核判据的真值表（与 repository 的候选谓词同义）。
func TestSweepCandidatePredicates(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	canceledAt := now.Add(-time.Minute)

	base := func() *domain.Subscription {
		return &domain.Subscription{
			ID: 1, UserID: 2, PlanID: 3, Status: domain.SubscriptionStatusActive,
			Source: domain.SubscriptionSourcePurchase, StartedAt: past,
			PeriodStart: past, PeriodEnd: future, AutoRenew: false,
		}
	}

	t.Run("A 排期开通", func(t *testing.T) {
		ok := base()
		require.True(t, sweepActivationCandidate(ok, now))
		notStarted := base()
		notStarted.StartedAt = future
		require.False(t, sweepActivationCandidate(notStarted, now), "锚点在将来 ⇒ 还没到点")
		dead := base()
		dead.Status = domain.SubscriptionStatusExpired
		require.False(t, sweepActivationCandidate(dead, now), "终态不复活")
		dead2 := base()
		dead2.Status = domain.SubscriptionStatusCanceled
		require.False(t, sweepActivationCandidate(dead2, now))
		canceled := base()
		canceled.CanceledAt = &canceledAt
		require.False(t, sweepActivationCandidate(canceled, now))
		// 存储 status 落后于真值时仍要命中（派生 pending 看不出来）。
		stale := base()
		stale.Status = domain.SubscriptionStatusPending
		require.True(t, sweepActivationCandidate(stale, now))
	})

	t.Run("B 自动续费", func(t *testing.T) {
		ok := base()
		ok.AutoRenew, ok.PeriodEnd = true, past
		require.True(t, sweepRenewalCandidate(ok, now))
		grace := base()
		grace.AutoRenew, grace.PeriodEnd = true, past
		grace.Status = domain.SubscriptionStatusGrace
		require.True(t, sweepRenewalCandidate(grace, now))
		notDue := base()
		notDue.AutoRenew, notDue.PeriodEnd = true, future
		require.False(t, sweepRenewalCandidate(notDue, now), "未到期末不续费")
		off := base()
		off.AutoRenew, off.PeriodEnd = false, past
		require.False(t, sweepRenewalCandidate(off, now), "关掉自动续费不由 B 续发")
		canceled := base()
		canceled.AutoRenew, canceled.PeriodEnd, canceled.CanceledAt = true, past, &canceledAt
		require.False(t, sweepRenewalCandidate(canceled, now))
		expired := base()
		expired.AutoRenew, expired.PeriodEnd = true, past
		expired.Status = domain.SubscriptionStatusExpired
		require.False(t, sweepRenewalCandidate(expired, now), "终态不在候选里")
	})

	t.Run("C 到期收口", func(t *testing.T) {
		ok := base()
		ok.PeriodEnd = past
		require.True(t, sweepExpiryCandidate(ok, now))
		notDue := base()
		require.False(t, sweepExpiryCandidate(notDue, now), "期末未到不收口")
		// auto_renew && grace 未用尽 ⇒ 留给 B。
		inGrace := base()
		inGrace.AutoRenew, inGrace.PeriodEnd, inGrace.GraceDays = true, past, 2
		require.False(t, sweepExpiryCandidate(inGrace, now), "宽限未用尽不收口")
		// 宽限用尽 ⇒ 收口。
		graceOver := base()
		graceOver.AutoRenew, graceOver.PeriodEnd, graceOver.GraceDays = true, past.Add(-48*time.Hour), 2
		require.True(t, sweepExpiryCandidate(graceOver, now))
		// 关掉自动续费 = 期末即到期（不白拿 grace_days）。
		off := base()
		off.PeriodEnd, off.GraceDays = past, 5
		require.True(t, sweepExpiryCandidate(off, now))
		// 采购待支付不是到期（由弃单清理/订单驱动）。
		purchasePending := base()
		purchasePending.PeriodEnd = past
		purchasePending.Status = domain.SubscriptionStatusPending
		require.False(t, sweepExpiryCandidate(purchasePending, now))
		dead := base()
		dead.PeriodEnd, dead.Status = past, domain.SubscriptionStatusExpired
		require.False(t, sweepExpiryCandidate(dead, now))
		canceled := base()
		canceled.PeriodEnd, canceled.CanceledAt = past, &canceledAt
		require.False(t, sweepExpiryCandidate(canceled, now))
	})
}

// TestSweepRenewalPrice 续费价的 D6 判据与「不可收费」哨兵（评审 B 的 M3 / Low 1）。
//
// 这两条是**唯一**决定扣款金额与 `cycles.price` 的判据，此前零覆盖：现价优先 / 软删
// 回落 / 最终价 0 时不能报 `ErrInternal`（每 tick 一次会让 /ops 的 failures 变成噪音）。
func TestSweepRenewalPrice(t *testing.T) {
	now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	current := &domain.SubscriptionPlan{Name: "price-current", Price: 9_000, RenewAtCurrentPrice: true}
	locked := &domain.SubscriptionPlan{Name: "price-locked", Price: 9_000}
	deleted := &domain.SubscriptionPlan{Name: "price-deleted", Price: 9_000, RenewAtCurrentPrice: true, DeletedAt: &now}
	for _, tc := range []struct {
		name      string
		plan      *domain.SubscriptionPlan
		locked    int64
		wantPrice int64
		wantName  string
	}{
		{"RenewAtCurrentPrice=true ⇒ 现价覆盖锁定价", current, 6_000, 9_000, "price-current"},
		{"RenewAtCurrentPrice=false ⇒ 锁定价", locked, 6_000, 6_000, "price-locked"},
		{"套餐软删 ⇒ 回落锁定价", deleted, 6_000, 6_000, "#999"},
		{"sub.Price=0 但现价可收费 ⇒ 按现价（不是跳过）", current, 0, 9_000, "price-current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := &domain.Subscription{ID: 7, PlanID: 999, Price: tc.locked}
			price, planName, err := renewalPrice(sub, tc.plan)
			require.NoError(t, err)
			require.Equal(t, tc.wantPrice, price)
			require.Equal(t, tc.wantName, planName)
		})
	}

	t.Run("最终价 0 ⇒ 跳过哨兵（不是 ErrInternal）", func(t *testing.T) {
		plan := &domain.SubscriptionPlan{Name: "price-zero"}
		price, planName, err := renewalPrice(&domain.Subscription{ID: 7, PlanID: 999}, plan)
		require.Error(t, err)
		require.Zero(t, price)
		require.Empty(t, planName, "跳过路径不带套餐名")
		require.ErrorIs(t, err, errRenewalPriceSkipped)
		require.NotErrorIs(t, err, domain.ErrInternal,
			"每 tick 都会走到这里：报 ErrInternal 会让 /ops 的 failures 永远在涨")
	})

	t.Run("套餐行消失 ⇒ 用锁定价继续续费", func(t *testing.T) {
		svc, fs, _ := sweepTestService(t, "")
		u := sweepMailUser(t, fs, "missing@example.com")
		start := now.AddDate(0, 0, -30)
		sub := fs.seedSubscription(domain.Subscription{
			UserID: u.ID, PlanID: 999, Price: 6_000, Allowance: 1_000, AutoRenew: true,
			Source: domain.SubscriptionSourcePurchase, Status: domain.SubscriptionStatusActive,
			PeriodKind: domain.PeriodKindDays, PeriodCount: 30, AnchorDay: start.Day(),
			StartedAt: start, PeriodStart: start, PeriodEnd: now,
		})
		fs.seedCycle(domain.SubscriptionCycle{SubscriptionID: sub.ID, PlanID: sub.PlanID, PeriodStart: start, PeriodEnd: now})
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		outcome, reminder, err := w.renewOne(t.Context(), sub.ID, now)
		require.NoError(t, err)
		require.Equal(t, sweepInsufficient, outcome)
		require.NotNil(t, reminder)
		require.EqualValues(t, 6_000, reminder.amount)
		require.Equal(t, "#999", reminder.planName)
	})
}

// TestSweepRoundIsSlow 慢轮判据的边界（纯谓词：`sweep` 只负责取耗时与写日志）。
func TestSweepRoundIsSlow(t *testing.T) {
	require.Equal(t, 5*time.Second, subscriptionSweepSlowRoundThreshold,
		"spec §5 的行为项：阈值 5s（改它等于改告警口径）")
	require.False(t, sweepRoundIsSlow(0))
	require.False(t, sweepRoundIsSlow(subscriptionSweepSlowRoundThreshold-time.Millisecond))
	require.True(t, sweepRoundIsSlow(subscriptionSweepSlowRoundThreshold), "阈值本身算慢轮（>=）")
	require.True(t, sweepRoundIsSlow(30*time.Second))
}

// TestSweepMetricFailureKeepsOldValue 指标查询失败：保留旧值 + 不写成整轮失败
// （spec §1.8/§5：不阻塞动作）。
func TestSweepMetricFailureKeepsOldValue(t *testing.T) {
	svc, _, _ := sweepTestService(t, "")
	store := newSweepUnitStore()
	store.metricErr = errors.New("metric boom")
	w := NewSubscriptionSweepWorker(svc, store, nil) // nil log：Warn 必须被守卫

	w.sweep(context.Background())
	stats := w.Stats().(SubscriptionSweepStats)
	require.Equal(t, int64(1), stats.Runs)
	require.NotZero(t, stats.LastSuccessUnixMs, "指标失败不是整轮失败（动作都成功了）")
	require.Empty(t, stats.LastError, "指标失败只 Warn，不写 last_error")
	require.Zero(t, stats.IssueLagSeconds)
}

// TestSweepRoundFailureAccounting 动作失败会记 failures + last_error，且**不**推进
// last_success（/ops 才能看出「这一轮没跑干净」）。
func TestSweepRoundFailureAccounting(t *testing.T) {
	svc, _, _ := sweepTestService(t, "")
	store := &failingSweepStore{sweepUnitStore: newSweepUnitStore()}
	w := NewSubscriptionSweepWorker(svc, store, nil)

	w.sweep(context.Background())
	stats := w.Stats().(SubscriptionSweepStats)
	require.Equal(t, int64(1), stats.Runs)
	require.Equal(t, int64(1), stats.Failures, "候选查询失败计入 failures")
	require.Zero(t, stats.LastSuccessUnixMs, "有错的一轮不得推进 last_success")
	require.Contains(t, stats.LastError, "activation candidates")
}

// failingSweepStore 只让动作 A 的候选查询失败（其余动作正常）。
type failingSweepStore struct{ *sweepUnitStore }

func (s *failingSweepStore) ListSweepActivationIDs(context.Context, time.Time, int) ([]int64, error) {
	return nil, fmt.Errorf("activation candidates: boom")
}

// TestSweepErrorTextTruncated last_error 截断（一轮 200 个订阅错误不得撑爆 /ops）。
func TestSweepErrorTextTruncated(t *testing.T) {
	require.Empty(t, sweepErrorText(nil))
	long := errors.New(string(make([]byte, subscriptionSweepErrorMaxChars+50)))
	got := sweepErrorText(long)
	require.LessOrEqual(t, len(got), subscriptionSweepErrorMaxChars+len("…"))
	require.True(t, len(got) < len(long.Error()))
}

// TestSweepIsGone 「行消失」不是失败（候选与锁之间的正常竞态）。
func TestSweepIsGone(t *testing.T) {
	require.False(t, sweepIsGone(nil))
	require.True(t, sweepIsGone(fmt.Errorf("wrapped: %w", repository.ErrNotFound)))
	require.False(t, sweepIsGone(errors.New("boom")))
}

// --- 事件保留期清理（spec subscription-reports §4.3 / F4） ---

// sweepTestServiceWith 造带指定设置的 sweep Service（设置在快照 Load 之前写入，
// 因此 `settingIntOr` 读到的是注入值）。
func sweepTestServiceWith(t *testing.T, settings map[string]string) (*Service, *fakeStore) {
	t.Helper()
	ctx := context.Background()
	fs := newFakeStore()
	for k, v := range settings {
		_, err := fs.SetSetting(ctx, k, domain.SettingTypeNumber, v)
		require.NoError(t, err)
	}
	snap := settingssnap.New(fs, nil)
	require.NoError(t, snap.Load(ctx))
	return &Service{store: fs, inv: &invRecorder{}, settings: snap}, fs
}

// TestSubscriptionSweepPruneEvents 事件保留期清理的四条不变量（F4）：
//
//   - **墙钟节拍**：首轮清理，之后 `<1h` 跳过、`>=1h` 再清理（不是按轮数）；
//   - **cutoff 有界批**：`now − events_retention_days`，batch = 500；
//   - **计数**：删除行数进 `SweepResult.EventsPruned` 与累计 `Stats().EventsPruned`；
//   - **失败不阻塞**：清理失败只 Warn，本轮不记失败、不写 `last_error`、不推进计数。
func TestSubscriptionSweepPruneEvents(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	newWorker := func(t *testing.T, settings map[string]string, store *sweepUnitStore) *SubscriptionSweepWorker {
		t.Helper()
		svc, _ := sweepTestServiceWith(t, settings)
		return NewSubscriptionSweepWorker(svc, store, sweepTestLogger(t))
	}

	t.Run("首轮清理 + 墙钟节拍", func(t *testing.T) {
		store := newSweepUnitStore()
		store.pruned = 7
		w := newWorker(t, nil, store)

		res, err := w.SweepOnce(ctx, base)
		require.NoError(t, err)
		require.Equal(t, int64(7), res.EventsPruned)
		calls, cutoffs, batches := store.pruneSnapshot()
		require.Equal(t, 1, calls)
		require.Equal(t, base.AddDate(0, 0, -365), cutoffs[0], "cutoff = now − 保留期（缺省 365 天）")
		require.Equal(t, []int{500}, batches, "单批有界 500 行")

		// 30 分钟后：未到 1h ⇒ 不清理（墙钟判据，不是轮数）。
		res, err = w.SweepOnce(ctx, base.Add(30*time.Minute))
		require.NoError(t, err)
		require.Zero(t, res.EventsPruned)
		calls, _, _ = store.pruneSnapshot()
		require.Equal(t, 1, calls, "不足 1h 不得清理")

		// 61 分钟后：再清理一次，cutoff 跟着前进。
		store.pruned = 3
		res, err = w.SweepOnce(ctx, base.Add(61*time.Minute))
		require.NoError(t, err)
		require.Equal(t, int64(3), res.EventsPruned)
		calls, cutoffs, _ = store.pruneSnapshot()
		require.Equal(t, 2, calls)
		require.Equal(t, base.Add(61*time.Minute).AddDate(0, 0, -365), cutoffs[1])

	})

	t.Run("sweep() 把删除行数累计进 Stats（/ops 的 events_pruned）", func(t *testing.T) {
		store := newSweepUnitStore()
		store.pruned = 7
		w := newWorker(t, nil, store)
		w.now = func() time.Time { return base }
		w.sweep(ctx) // 轮循环的生产路径：SweepOnce + 指标 + 累计
		stats, ok := w.Stats().(SubscriptionSweepStats)
		require.True(t, ok)
		require.Equal(t, int64(7), stats.EventsPruned)
		require.Equal(t, int64(1), stats.Runs)

		// 未到节拍的第二轮不改变计数（也不清零）。
		w.now = func() time.Time { return base.Add(30 * time.Minute) }
		w.sweep(ctx)
		stats, ok = w.Stats().(SubscriptionSweepStats)
		require.True(t, ok)
		require.Equal(t, int64(7), stats.EventsPruned)
		require.Equal(t, int64(2), stats.Runs)
	})

	t.Run("保留期来自运行时设置", func(t *testing.T) {
		store := newSweepUnitStore()
		w := newWorker(t, map[string]string{domain.SettingSubscriptionEventsRetentionDays: "90"}, store)
		_, err := w.SweepOnce(ctx, base)
		require.NoError(t, err)
		_, cutoffs, _ := store.pruneSnapshot()
		require.Equal(t, base.AddDate(0, 0, -90), cutoffs[0], "cutoff 跟随 subscription.events_retention_days")
	})

	t.Run("脏值（< Min 30）夹到下限", func(t *testing.T) {
		store := newSweepUnitStore()
		w := newWorker(t, map[string]string{domain.SettingSubscriptionEventsRetentionDays: "5"}, store)
		_, err := w.SweepOnce(ctx, base)
		require.NoError(t, err)
		_, cutoffs, _ := store.pruneSnapshot()
		require.Equal(t, base.AddDate(0, 0, -30), cutoffs[0], "保留期脏值不得把审计事件删到只剩 5 天")
	})

	t.Run("清理失败只 Warn：本轮不记失败、不写 last_error、不推进计数", func(t *testing.T) {
		store := newSweepUnitStore()
		store.pruneErr = errors.New("delete boom")
		w := newWorker(t, nil, store)
		res, err := w.SweepOnce(ctx, base)
		require.NoError(t, err, "维护动作失败不得让整轮变成失败轮")
		require.Zero(t, res.EventsPruned)
		require.Zero(t, res.Failures, "维护失败不进 failures（业务轮的口径）")

		stats, ok := w.Stats().(SubscriptionSweepStats)
		require.True(t, ok)
		require.Zero(t, stats.EventsPruned)
		require.Empty(t, stats.LastError, "维护失败不写 last_error")
	})

	t.Run("零值/nil worker 安全", func(t *testing.T) {
		var nilWorker *SubscriptionSweepWorker
		require.False(t, nilWorker.pruneDue(base), "nil 接收者不清理（零值安全）")
		var zero SubscriptionSweepWorker
		require.True(t, zero.pruneDue(base), "零值 worker 的 lastPrune 是零时刻 ⇒ 首轮即到节拍")
	})
}

// TestPendingSlotConflictClassification 是「只把唯一违规当可预期失败」的判据（评审 B
// 的 L8）：仓储把 23505（唯一冲突）与 23503（外键竞态）**都**归一成 `ErrConflict`，
// 但只有前者是 0024 的槽级唯一冲突——后者是真实的写入故障，若也被打上
// `pending_slot_conflict` 就会被 `renewOne` 吞成 Warn（不计 `Failures`），`/ops`
// 永远看不到它。
func TestPendingSlotConflictClassification(t *testing.T) {
	// 仓储的 `subscriptionWriteErr` 把原始 PG 错误包进 `ErrConflict` 的错误链
	// （`%w`，见那里的注释），service 侧看到的就是这个形状。
	normalized := func(code string) error {
		return fmt.Errorf("%w: create subscription order: %w",
			repository.ErrConflict, &pgconn.PgError{Code: code, Message: "boom"})
	}

	t.Run("23505 唯一违规 ⇒ 可预期失败的哨兵", func(t *testing.T) {
		err := pendingSlotConflictErr(42, 3, normalized("23505"))
		require.ErrorIs(t, err, errPendingSlotConflict)
		require.ErrorIs(t, err, repository.ErrConflict, "错误链必须保留（调用方仍能判 409）")
		require.Contains(t, err.Error(), "subscription 42 slot 3", "哨兵要带上定位信息")
	})

	t.Run("23503 外键违规 ⇒ 原样返回（计入 Failures）", func(t *testing.T) {
		in := normalized("23503")
		err := pendingSlotConflictErr(42, 3, in)
		require.NotErrorIs(t, err, errPendingSlotConflict,
			"外键竞态不得被标成 pending_slot_conflict（那会让 /ops 一直绿）")
		require.ErrorIs(t, err, in, "真实失败必须原样交出去")
	})

	t.Run("没有 SQLSTATE 的冲突 ⇒ 原样返回", func(t *testing.T) {
		for _, in := range []error{
			errors.New("boom"),
			fmt.Errorf("%w: conflict without a pg error", repository.ErrConflict),
		} {
			err := pendingSlotConflictErr(1, 0, in)
			require.NotErrorIs(t, err, errPendingSlotConflict)
			require.ErrorIs(t, err, in)
		}
	})
}

// ---------- E3：续费失败/宽限提醒（邮件入队门 + 隐私形状门） ----------

// sweepMailRecorder 邮件入队替身（记录任务、错误可注入）。
type sweepMailRecorder struct {
	mu    sync.Mutex
	tasks []MailSendTask
	err   error
}

func (r *sweepMailRecorder) Enqueue(task MailSendTask) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.tasks = append(r.tasks, task)
	return nil
}

func (r *sweepMailRecorder) snapshot() []MailSendTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]MailSendTask(nil), r.tasks...)
}

// sweepMailUserErrStore 只覆盖 `GetUser`（提醒邮件的收件人解析），其余委托 fakeStore。
type sweepMailUserErrStore struct {
	*fakeStore
	err error
}

func (s sweepMailUserErrStore) GetUser(context.Context, int64) (*domain.User, error) {
	return nil, s.err
}

// sweepMailService 造一个带邮件面的 sweep 测试 Service：设置快照 + 可注入的
// `mailEnqueue`（生产由组合根注入，测试直接写字段）。
func sweepMailService(t *testing.T, overrides map[string]string) (*Service, *fakeStore) {
	t.Helper()
	svc, fs, _ := sweepTestService(t, "")
	sweepMailSettings(t, svc, fs, overrides)
	return svc, fs
}

// sweepMailDebugLogger 造一个 **debug** 级文件 logger（跳过路径必须留痕：Debug 是
// 「预期内跳过」的唯一证据；info 级 logger 会把它们静默掉）。
func sweepMailDebugLogger(t *testing.T) (*logx.Logger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sweep-debug.json")
	logger, err := logx.New("debug", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, logger.Close()) })
	return logger, path
}

// sweepMailSettings 写 mail.* 设置并重载快照（enabled+host+from+port 四件套判据
// 留在 `settingssnap.MailConfig()`，测试不复制它）。
func sweepMailSettings(t *testing.T, svc *Service, fs *fakeStore, overrides map[string]string) {
	t.Helper()
	settings := map[string]string{
		"mail.enabled":      "true",
		"mail.smtp_host":    "127.0.0.1",
		"mail.smtp_port":    "2525",
		"mail.from_address": "from@example.com",
		"mail.tls":          "none",
	}
	for k, v := range overrides {
		settings[k] = v
	}
	setMailSettings(t, fs, svc, settings)
}

// sweepMailUser 种一个带邮箱的用户（提醒邮件的收件人来源）。
func sweepMailUser(t *testing.T, fs *fakeStore, email string) *domain.User {
	t.Helper()
	u, err := fs.CreateUser(context.Background(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	return u
}

// request 提醒载荷的构造（`renewWithBalanceTx` newOrder 分支的同一组字段）。
func sweepMailPayload(userID int64, planName string, periodEnd time.Time, graceDays int, amount int64) *renewalFailedMail {
	return &renewalFailedMail{
		userID: userID, planName: planName, periodEnd: periodEnd,
		graceDays: graceDays, amount: amount,
	}
}

// TestSweepRenewalMailGate 入队门的真值表（E3-4/E3-5 的 service 面）：未装配 / 未配置 /
// 无邮箱 / 读用户失败 / 队列满 ⇒ **至多一封且不报错**；成功 ⇒ 任务字段正确。
//
// 为什么这些判据在这里而不在 PG：它们全是**入队前的守卫**，与 SQL 无关；PG 侧只需钉住
// 「新建 pending 单那一轮才产生载荷」（见 `subscription_sweep_pg_test.go` 的 E3 用例）。
func TestSweepRenewalMailGate(t *testing.T) {
	ctx := context.Background()
	periodEnd := time.Date(2027, 1, 15, 10, 0, 0, 0, time.UTC)

	t.Run("nil 载荷（复用/余额足/免单/已付单）⇒ 不入队", func(t *testing.T) {
		svc, _ := sweepMailService(t, nil)
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		w.enqueueRenewalMail(ctx, 42, nil)
		require.Empty(t, rec.snapshot())
	})

	t.Run("邮件未配置完整 ⇒ 跳过（enabled 但缺 host）", func(t *testing.T) {
		svc, fs := sweepMailService(t, map[string]string{"mail.smtp_host": ""})
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, "sub@example.com")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		w.enqueueRenewalMail(ctx, 42, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		require.Empty(t, rec.snapshot(), "只判 mail.enabled 会把任务丢给一个永远失败的通道")
	})

	t.Run("mail.enabled=false ⇒ 跳过", func(t *testing.T) {
		svc, fs := sweepMailService(t, map[string]string{"mail.enabled": "false"})
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, "sub@example.com")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		w.enqueueRenewalMail(ctx, 42, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		require.Empty(t, rec.snapshot())
	})

	t.Run("用户没有邮箱 ⇒ 跳过", func(t *testing.T) {
		svc, fs := sweepMailService(t, nil)
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, "")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		w.enqueueRenewalMail(ctx, 42, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		require.Empty(t, rec.snapshot())
	})

	t.Run("GetUser 失败 ⇒ 跳过且不 panic", func(t *testing.T) {
		svc, fs := sweepMailService(t, nil)
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, "sub@example.com")
		svc.store = sweepMailUserErrStore{fakeStore: fs, err: errors.New("db is down")}
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		w.enqueueRenewalMail(ctx, 42, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		require.Empty(t, rec.snapshot())
	})

	t.Run("用户行缺失（GetUser 返回 nil）⇒ 跳过", func(t *testing.T) {
		svc, _ := sweepMailService(t, nil)
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		w.enqueueRenewalMail(ctx, 42, sweepMailPayload(9999, "Pro 30d", periodEnd, 3, 1_000_000_000))
		require.Empty(t, rec.snapshot())
	})

	t.Run("队列满（Enqueue 报错）⇒ 丢弃不补发、不上抛", func(t *testing.T) {
		svc, fs := sweepMailService(t, nil)
		rec := &sweepMailRecorder{err: ErrMailQueueFull}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, "sub@example.com")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		require.NotPanics(t, func() {
			w.enqueueRenewalMail(ctx, 42, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		})
		require.Empty(t, rec.snapshot(), "队列满 = 丢弃（至多一封，不重试、不补发）")
	})

	t.Run("成功 ⇒ 任务字段（purpose/收件人/变量/时区格式化）", func(t *testing.T) {
		svc, fs := sweepMailService(t, nil)
		// 锚点时区注入 +08:00：`{{period_end}}` 必须按订阅锚点格式化（UTC 会串日）。
		loc := time.FixedZone("CST", 8*3600)
		svc.subLoc = loc
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, "sub@example.com")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		w.enqueueRenewalMail(ctx, 42, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_500_000_000))

		tasks := rec.snapshot()
		require.Len(t, tasks, 1, "一轮至多一封")
		task := tasks[0]
		require.Equal(t, "sub@example.com", task.To)
		require.Equal(t, domain.EmailTemplateSubscriptionRenewalFailed, task.Purpose)
		require.Equal(t, "Pro 30d", task.PlanName)
		require.Equal(t, periodEnd.In(loc).Format(time.RFC3339), task.PeriodEnd,
			"period_end 由 sweep 侧按 subLocation() 预格式化（worker 不做时区推导）")
		require.Equal(t, "2027-01-15T18:00:00+08:00", task.PeriodEnd)
		require.Equal(t, 3, task.GraceDays)
		require.EqualValues(t, 1_500_000_000, task.AmountMillis, "金额单位 = 1e-9 USD（原样交给 worker 定点格式化）")
	})

	t.Run("PeriodEnd 为 UTC 锚点时按 UTC 偏移格式化", func(t *testing.T) {
		svc, fs := sweepMailService(t, nil)
		require.Nil(t, svc.subLoc, "默认未注入 ⇒ subLocation() 回落 UTC")
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, "sub@example.com")
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))
		w.enqueueRenewalMail(ctx, 42, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		tasks := rec.snapshot()
		require.Len(t, tasks, 1)
		require.Equal(t, "2027-01-15T10:00:00Z", tasks[0].PeriodEnd)
	})
}

// sweepMailTxErrStore 只覆盖 `WithTx`（订阅写事务），其余读面委托 fakeStore：模拟 PG
// 在 40P01（死锁）/55P03（锁不可用）下的事务失败。
//
// 两种形态：
//   - `runClosure=false`：事务在第一条语句之前就失败（`renewOne` 的载荷恒为 nil）；
//   - `runClosure=true`：闭包**先照常跑完**（余额不足分支把提醒载荷攒出来），随后让
//     **提交**失败——这正是 E3-5 唯一真正危险的组合：`renewOne` 会带着**非 nil 的载荷**
//     返回错误。只有第一次尝试跑闭包（后续重试在语句前就失败），所以最终返回值仍是
//     「载荷 + error」，`SweepOnce` 若在错误分支入队就会当场发信。
type sweepMailTxErrStore struct {
	*fakeStore
	err        error
	runClosure bool
	attempts   int
	closureErr error
}

func (s *sweepMailTxErrStore) WithTx(ctx context.Context, fn func(repository.TxStore) error) error {
	s.attempts++
	if s.runClosure && s.attempts == 1 {
		s.closureErr = s.fakeStore.WithTx(ctx, fn)
	}
	return s.err
}

// TestSweepRenewalMailTxFailureSkipsEnqueue E3-5 的**行为面**：续费事务没提交时
// （40P01/55P03 重试耗尽）一封提醒都不许发。
//
// 形状门（`TestSubscriptionSweepMailPrivacyShape` 的位置断言）钉住「入队点在
// `case renewErr != nil:` 之后的 `default:` 分支」；这条用例在 fake 上真的把事务打成
// 死锁形态，让 `renewOne` 带着**非 nil 的载荷**返回错误，再断言 enqueuer 一次都没被
// 调用。真库无法确定性制造死锁，故注入缝只在 fake（`sweepMailTxErrStore`，照
// `sweepMailUserErrStore` 的写法）。
func TestSweepRenewalMailTxFailureSkipsEnqueue(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	// seedRenewal 造一个「余额不足 ⇒ 新建 pending 单 + 提醒载荷」的续费现场：
	// 用户余额 0 < 续费价 2e9、订阅到期 1 小时、auto_renew + grace 3 天。
	seedRenewal := func(t *testing.T, fs *fakeStore) *domain.Subscription {
		t.Helper()
		plan := fs.seedPlan(domain.SubscriptionPlan{
			Name: "Pro 30d", PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
			Price: 2_000_000_000, Allowance: 1_000_000_000, Enabled: true,
		})
		u := sweepMailUser(t, fs, "sub@example.com")
		periodStart := now.Add(-30*24*time.Hour - time.Hour)
		periodEnd := now.Add(-time.Hour)
		sub := fs.seedSubscription(domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: string(plan.PeriodKind), PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance, GraceDays: 3,
			Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
			StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
			AnchorDay: periodStart.Day(), AutoRenew: true,
		})
		fs.seedCycle(domain.SubscriptionCycle{
			SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0, PlanID: plan.ID,
			PeriodKind: string(plan.PeriodKind), PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			PeriodStart: periodStart, PeriodEnd: periodEnd, IssuedAt: periodStart,
		})
		return sub
	}

	t.Run("闭包已产生载荷、提交失败 ⇒ 整轮 0 封", func(t *testing.T) {
		// ① 先证明「载荷 + error」这个组合真的会出现（否则下面的 0 封没有证明力）。
		svc, fs := sweepMailService(t, nil)
		svc.mailEnqueue = &sweepMailRecorder{}
		sub := seedRenewal(t, fs)
		txStore := &sweepMailTxErrStore{fakeStore: fs, runClosure: true,
			err: &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}}
		svc.store = txStore
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t))

		outcome, reminder, err := w.renewOne(ctx, sub.ID, now)
		require.NoError(t, txStore.closureErr, "事务闭包本身必须跑通（载荷在里面产生）")
		require.Error(t, err)
		require.Equal(t, sweepInsufficient, outcome)
		require.NotNil(t, reminder, "余额不足且新建 pending 单 ⇒ 载荷非 nil")
		require.Equal(t, "Pro 30d", reminder.planName, "事务读取种好的套餐名")
		require.Equal(t, subscriptionWriteRetryAttempts, txStore.attempts,
			"40P01 必须走有界重试（总尝试 %d 次）", subscriptionWriteRetryAttempts)

		// ② 同一形态下跑整轮：载荷存在但事务失败 ⇒ 一封都不发。
		svc2, fs2 := sweepMailService(t, nil)
		rec := &sweepMailRecorder{}
		svc2.mailEnqueue = rec
		sub2 := seedRenewal(t, fs2)
		txStore2 := &sweepMailTxErrStore{fakeStore: fs2, runClosure: true,
			err: &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}}
		svc2.store = txStore2
		candidates := newSweepUnitStore()
		candidates.renewal = [][]int64{{sub2.ID}}
		w2 := NewSubscriptionSweepWorker(svc2, candidates, sweepTestLogger(t))

		res, err := w2.SweepOnce(ctx, now)
		require.Error(t, err, "事务失败必须上抛给调用方（整轮带错）")
		require.EqualValues(t, 1, res.Failures, "续费事务失败计 failure（邮件不是失败面）")
		require.Empty(t, rec.snapshot(), "载荷已产生但事务没提交 ⇒ 一封都不能发")
	})

	for _, code := range []string{"40P01", "55P03"} {
		t.Run(code+"：第一条语句前失败（重试耗尽）⇒ 0 封 + failure", func(t *testing.T) {
			svc, fs := sweepMailService(t, nil)
			rec := &sweepMailRecorder{}
			svc.mailEnqueue = rec
			sweepMailUser(t, fs, "sub@example.com") // 收件人齐全：跳过只可能来自事务失败
			txStore := &sweepMailTxErrStore{fakeStore: fs,
				err: &pgconn.PgError{Code: code, Message: "concurrent update, retry"}}
			svc.store = txStore

			candidates := newSweepUnitStore()
			candidates.renewal = [][]int64{{42}} // 动作 B 有一个候选订阅
			w := NewSubscriptionSweepWorker(svc, candidates, sweepTestLogger(t))

			res, err := w.SweepOnce(ctx, now)
			require.Error(t, err, "事务失败必须上抛给调用方（整轮带错）")
			require.EqualValues(t, 1, res.Failures, "续费事务失败计 failure（邮件不是失败面）")
			require.Equal(t, subscriptionWriteRetryAttempts, txStore.attempts,
				"40P01/55P03 必须走有界重试（总尝试 %d 次），不是一次就放弃",
				subscriptionWriteRetryAttempts)
			require.Empty(t, rec.snapshot(), "事务没提交 ⇒ 一封都不能发")
		})
	}
}

// TestSweepRenewalMailLogs 观测面：`lane=renew` + `mail=enqueued|skipped` +
// `subscription_id`，且**永不出现收件人邮箱**（E3-8 的行为面）。
//
// 五个场景共用一个 debug 级文件 logger（每次 Close 都要 fsync；分文件会让这条用例
// 白等几次磁盘同步），用不同的 `subscription_id` 区分来源。
func TestSweepRenewalMailLogs(t *testing.T) {
	ctx := context.Background()
	periodEnd := time.Date(2027, 1, 15, 10, 0, 0, 0, time.UTC)
	const recipient = "private-recipient@example.com"
	const lookupDetail, queueDetail = "synthetic lookup detail", "synthetic queue detail"
	logger, path := sweepMailDebugLogger(t)

	t.Run("enqueued（Info）", func(t *testing.T) {
		svc, fs := sweepMailService(t, nil)
		svc.log = logger
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, recipient)
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), logger)
		w.enqueueRenewalMail(ctx, 77, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		require.Len(t, rec.snapshot(), 1)
	})

	t.Run("skipped：未装配 MailEnqueue（Debug，mail_not_configured）", func(t *testing.T) {
		// 降级构造（测试替身/未注入 MAIL 面）不能 panic，也不能悄悄什么都不留：
		// 「没配邮件」是运维视角可查的事实，故与「邮件未配置完整」共用同一条 reason。
		svc, fs := sweepMailService(t, nil)
		svc.log = logger
		require.Nil(t, svc.mailEnqueue, "测试替身刻意不装配（生产由组合根注入）")
		u := sweepMailUser(t, fs, recipient)
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), logger)
		w.enqueueRenewalMail(ctx, 81, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
	})

	t.Run("skipped：邮件未配置（Debug）", func(t *testing.T) {
		svc, fs := sweepMailService(t, map[string]string{"mail.smtp_host": ""})
		svc.log = logger
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, recipient)
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), logger)
		w.enqueueRenewalMail(ctx, 78, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		require.Empty(t, rec.snapshot())
	})

	t.Run("skipped：GetUser 失败（Warn）", func(t *testing.T) {
		svc, fs := sweepMailService(t, nil)
		svc.log = logger
		rec := &sweepMailRecorder{}
		svc.mailEnqueue = rec
		u := sweepMailUser(t, fs, recipient)
		svc.store = sweepMailUserErrStore{fakeStore: fs, err: errors.New(lookupDetail)}
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), logger)
		w.enqueueRenewalMail(ctx, 79, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
		require.Empty(t, rec.snapshot())
	})

	t.Run("skipped：Enqueue 报错（Warn，含队列满）", func(t *testing.T) {
		svc, fs := sweepMailService(t, nil)
		svc.log = logger
		svc.mailEnqueue = &sweepMailRecorder{err: fmt.Errorf("%s: %w", queueDetail, ErrMailQueueFull)}
		u := sweepMailUser(t, fs, recipient)
		w := NewSubscriptionSweepWorker(svc, newSweepUnitStore(), logger)
		w.enqueueRenewalMail(ctx, 80, sweepMailPayload(u.ID, "Pro 30d", periodEnd, 3, 1_000_000_000))
	})

	output := readMailWorkerLog(t, logger, path)
	require.Contains(t, output, `"msg":"subscription sweep: renewal reminder enqueued"`)
	require.Contains(t, output, `"mail":"enqueued"`)
	require.Contains(t, output, `"subscription_id":77`)
	require.Contains(t, output, `"msg":"subscription sweep: renewal reminder skipped"`)
	require.Equal(t, 2, strings.Count(output, `"reason":"mail_not_configured"`),
		"两个跳过点（未装配 MailEnqueue / 邮件未配置完整）都必须留痕，共用同一 reason")
	require.Contains(t, output, `"subscription_id":81`)
	require.Contains(t, output, `"subscription_id":78`)
	require.Contains(t, output, `"msg":"subscription sweep: renewal reminder skipped (load user failed)"`)
	require.Contains(t, output, `"reason":"user_lookup_failed"`)
	require.Contains(t, output, `"subscription_id":79`)
	require.Contains(t, output, `"msg":"subscription sweep: renewal reminder enqueue failed"`)
	require.Contains(t, output, `"reason":"enqueue_failed"`)
	require.Contains(t, output, `"subscription_id":80`)
	require.Contains(t, output, `"lane":"renew"`)
	require.Equal(t, 2, strings.Count(output, `"level":"warn"`))
	require.Equal(t, 4, strings.Count(output, `"mail":"skipped"`))
	require.NotContains(t, output, `"error":`)
	require.NotContains(t, output, lookupDetail)
	require.NotContains(t, output, queueDetail)
	require.NotContains(t, output, recipient, "日志禁止出现收件人邮箱")
	require.NotContains(t, output, "Pro 30d", "日志不落模板变量")
	require.NotContains(t, output, "from@example.com", "SMTP 配置不进日志")
}

// TestSubscriptionSweepMailPrivacyShape 源码形状门（E3-8）：sweep 侧**永不**用
// `logx.String("email", …)` 这类字段（`auth_email.go:68` 是反例先例），且入队只发生在
// 事务之外、载荷只有一个构造点。
//
// 为什么必须钉源码：隐私是「没写」的性质，行为用例只能证明被测路径没写；这条门把
// 「以后有人在 sweep 里顺手加一条带邮箱的日志」变成红灯。
func TestSubscriptionSweepMailPrivacyShape(t *testing.T) {
	src, err := os.ReadFile("subscription_sweep.go")
	require.NoError(t, err)
	text := string(src)

	t.Run("禁止 email 字段（含反例写法）", func(t *testing.T) {
		for _, forbidden := range []string{
			`logx.String("email"`,
			`logx.String("to"`,
			`logx.String("recipient"`,
			`logx.String("body"`,
		} {
			require.NotContains(t, text, forbidden,
				"sweep 日志禁止 %s（邮箱/正文只属于投递面，不进日志）", forbidden)
		}
	})

	t.Run("观测字段固定 lane=renew + mail=enqueued|skipped + subscription_id", func(t *testing.T) {
		require.Contains(t, text, `logx.String("mail", "enqueued")`)
		require.Contains(t, text, `logx.String("mail", "skipped")`)
		require.Contains(t, text, `logx.String("lane", "renew")`)
		require.Contains(t, text, `logx.Int64("subscription_id", subID)`)
	})

	t.Run("邮箱值只在两处出现（判空 + 任务字段）", func(t *testing.T) {
		// 黑名单只挡「已知的坏写法」，绕过它的写法（`logx.String("to", user.Email)`、
		// `logx.Any("addr", user.Email)`、事件载荷里的邮箱……）都会漏过去。这一条把
		// **邮箱值本身**在 sweep 里的落点钉死：目前恰好两处——`user.Email == ""` 的
		// 判空与 `To: user.Email` 的任务字段。新增第三处立刻让计数变 3 ⇒ 红灯，逼改动
		// 者先回答「这里为什么需要读邮箱」。
		require.Equal(t, 2, strings.Count(text, "user.Email"),
			"sweep 只允许「判空 + 任务字段」两处出现邮箱值（日志/事件/审计都不许）")
	})

	t.Run("载荷只有一个构造点（新建 pending 单那一轮）", func(t *testing.T) {
		require.Equal(t, 1, strings.Count(text, "&renewalFailedMail{"),
			"提醒载荷只允许在 renewWithBalanceTx 的 newOrder 分支构造")
		require.Equal(t, 1, strings.Count(text, "svc.mailEnqueue.Enqueue("),
			"入队只有一个出口（enqueueRenewalMail）")
		require.Equal(t, 1, strings.Count(text, "w.enqueueRenewalMail("),
			"入队只有一个调用点（SweepOnce 的 err==nil 分支，事务提交之后）")
	})

	// E3-5 的**分支绑定**：只有「计数 == 1」并不说明那一次调用长在哪个分支上——把调用
	// 挪进 `case renewErr != nil:`（事务失败也发提醒）或挪到 `switch outcome` 之后
	// （只给 renew 成功的用户发）都不会改变计数。下面用**位置**把它钉回 `default:`
	// 分支，并额外证明它不在 `renewOne` 的事务闭包里。
	//
	// 只做「`case renewErr != nil:` 在调用点之前 / `switch outcome {` 在调用点之后」
	// 两条是不够的：把调用挪进失败分支的**函数体**里，两条依然成立。所以第三条断言
	// 取 [失败分支标签, outcome 分派) 这一段，要求调用点之前出现 `default:` 且不再出现
	// 别的 `case ` 标签——即调用点是 `default:` 分支的第一段代码。
	t.Run("入队点在「事务已提交」的 default 分支（E3-5）", func(t *testing.T) {
		idx := strings.Index(text, "w.enqueueRenewalMail(")
		require.GreaterOrEqual(t, idx, 0)

		// ① 在**续费车道**里（动作 B），而不是别的车道顺手发提醒。
		renewLane := strings.Index(text, "// --- B 自动续费 ---")
		require.GreaterOrEqual(t, renewLane, 0, "动作 B 的段落锚点必须存在")
		require.Less(t, renewLane, idx, "入队点必须在动作 B（自动续费）的循环里")

		// ② 在 `case renewErr != nil:` **之后**：事务失败分支在前，入队点只能落在它后面。
		failBranch := strings.Index(text, "case renewErr != nil:")
		require.GreaterOrEqual(t, failBranch, 0, "动作 B 的失败分支锚点必须存在")
		require.Less(t, failBranch, idx,
			"入队点必须在 `case renewErr != nil:` 之后：事务失败时一封都不能发")

		// ③ 在 `switch outcome {` **之前**：入队发生在 outcome 分派前，与续费结果
		// （renewed/insufficient/expired）无关——提醒是「新单已提交」的后果，不是
		// 「续费成功」的奖励。
		outcomeSwitch := strings.Index(text, "switch outcome {")
		require.GreaterOrEqual(t, outcomeSwitch, 0, "outcome 分派锚点必须存在")
		require.Less(t, idx, outcomeSwitch,
			"入队点必须在 `switch outcome {` 之前（default 分支内），否则只有部分续费结果会发提醒")

		// ④ 落在 `default:` 分支（= `renewErr == nil` = 事务已提交），且是它的第一段代码。
		seg := text[failBranch:outcomeSwitch]
		callRel := strings.Index(seg, "w.enqueueRenewalMail(")
		require.GreaterOrEqual(t, callRel, 0,
			"入队点必须夹在 `case renewErr != nil:` 与 `switch outcome {` 之间")
		head := strings.TrimPrefix(seg[:callRel], "case renewErr != nil:")
		require.Contains(t, head, "default:",
			"入队点必须在 `default:` 分支里（事务已提交才发提醒）")
		require.NotContains(t, strings.ReplaceAll(head, "default:", ""), "case ",
			"入队点前面不得再有别的 `case ` 标签：否则它是某个（失败的）分支里的代码")

		// ⑤ 不在 `renewOne` 的**事务闭包**里：入队点落在 `renewOne` 函数体之外
		// （文件顺序上 `SweepOnce` 在前，故这里判「不在 [start, end] 区间内」）。
		renewOneStart := strings.Index(text, "func (w *SubscriptionSweepWorker) renewOne(")
		require.GreaterOrEqual(t, renewOneStart, 0)
		renewOneEnd := renewOneStart + strings.Index(text[renewOneStart:], "\n}\n")
		require.GreaterOrEqual(t, renewOneEnd, renewOneStart)
		require.True(t, idx < renewOneStart || idx > renewOneEnd,
			"入队点不在 renewOne（事务闭包）内：事务里入队会留下「邮件发了、续费回滚了」的窗口")
	})

	t.Run("renewOne 每次尝试重置载荷", func(t *testing.T) {
		start := strings.Index(text, "func (w *SubscriptionSweepWorker) renewOne(")
		require.GreaterOrEqual(t, start, 0)
		end := strings.Index(text[start:], "\n}\n")
		require.GreaterOrEqual(t, end, 0)
		body := text[start : start+end]
		reset := strings.Index(body, "mail = nil")
		require.GreaterOrEqual(t, reset, 0, "重试必须重置载荷（上一次尝试的邮件不得带进重试）")
		lock := strings.Index(body, "GetSubscriptionForUpdate")
		require.GreaterOrEqual(t, lock, 0)
		require.Less(t, reset, lock, "重置必须在事务闭包的**开头**（第一句 SQL 之前）")
		require.Equal(t, 1, strings.Count(body, "mail = nil"),
			"重置只写一次：多个重置点会让「哪一次尝试的载荷生效」变成不可读的事")
	})
}

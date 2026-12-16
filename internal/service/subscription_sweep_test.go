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

func (s *sweepUnitStore) ListSweepRenewalIDs(context.Context, time.Time, int) ([]int64, error) {
	return s.next("renewal", &s.renewal), nil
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

	// 等首轮跑完（候选集被查询过一次）再停机。
	require.Eventually(t, func() bool { return store.callCount("activation") >= 1 },
		time.Second, time.Millisecond, "首轮必须立即执行（不等第一个 tick）")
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
	w := NewSubscriptionSweepWorker(svc, store, sweepTestLogger(t))

	res, err := w.SweepOnce(context.Background(), time.Now().UTC())
	require.NoError(t, err, "候选行在事务里消失不是失败（幂等跳过）")
	require.Zero(t, res.Failures)
	require.Zero(t, res.Activated)
	for _, name := range []string{"activation", "renewal", "expiry", "abandoned"} {
		require.Equal(t, 1, store.callCount(name), "%s 单趟有界：满批也只查一次", name)
	}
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
	ctx := context.Background()
	newWorker := func(t *testing.T) (*SubscriptionSweepWorker, *fakeStore) {
		t.Helper()
		svc, fs, _ := sweepTestService(t, "")
		return NewSubscriptionSweepWorker(svc, newSweepUnitStore(), sweepTestLogger(t)), fs
	}
	mkPlan := func(t *testing.T, fs *fakeStore, name string, price int64, atCurrent bool) *domain.SubscriptionPlan {
		t.Helper()
		p, err := fs.CreatePlan(ctx, &domain.SubscriptionPlan{
			Name: name, PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
			Price: price, Enabled: true, RenewAtCurrentPrice: atCurrent,
		})
		require.NoError(t, err)
		return p
	}

	t.Run("RenewAtCurrentPrice=true ⇒ 现价覆盖锁定价", func(t *testing.T) {
		w, fs := newWorker(t)
		plan := mkPlan(t, fs, "price-current", 9_000, true)
		sub := &domain.Subscription{ID: 7, PlanID: plan.ID, Price: 6_000}
		price, err := w.renewalPrice(ctx, sub)
		require.NoError(t, err)
		require.EqualValues(t, 9_000, price, "D6：现价 9000 覆盖成交锁定价 6000")
	})

	t.Run("RenewAtCurrentPrice=false ⇒ 锁定价", func(t *testing.T) {
		w, fs := newWorker(t)
		plan := mkPlan(t, fs, "price-locked", 9_000, false)
		sub := &domain.Subscription{ID: 7, PlanID: plan.ID, Price: 6_000}
		price, err := w.renewalPrice(ctx, sub)
		require.NoError(t, err)
		require.EqualValues(t, 6_000, price, "关掉现价续费 ⇒ 按成交锁定价扣")
	})

	t.Run("套餐软删 ⇒ 回落锁定价", func(t *testing.T) {
		w, fs := newWorker(t)
		plan := mkPlan(t, fs, "price-deleted", 9_000, true)
		require.NoError(t, fs.SoftDeletePlan(ctx, plan.ID))
		sub := &domain.Subscription{ID: 7, PlanID: plan.ID, Price: 6_000}
		price, err := w.renewalPrice(ctx, sub)
		require.NoError(t, err)
		require.EqualValues(t, 6_000, price, "软删目录不得影响扣款")
	})

	t.Run("sub.Price=0 但现价可收费 ⇒ 按现价（不是跳过）", func(t *testing.T) {
		w, fs := newWorker(t)
		plan := mkPlan(t, fs, "price-zero-locked", 9_000, true)
		sub := &domain.Subscription{ID: 7, PlanID: plan.ID, Price: 0}
		price, err := w.renewalPrice(ctx, sub)
		require.NoError(t, err)
		require.EqualValues(t, 9_000, price,
			"判据必须落在**最终价**上：先按 D6 算价，再判能否收费")
	})

	t.Run("最终价 0 ⇒ 跳过哨兵（不是 ErrInternal）", func(t *testing.T) {
		w, fs := newWorker(t)
		plan := mkPlan(t, fs, "price-zero", 0, false)
		sub := &domain.Subscription{ID: 7, PlanID: plan.ID, Price: 0}
		price, err := w.renewalPrice(ctx, sub)
		require.Error(t, err)
		require.Zero(t, price)
		require.ErrorIs(t, err, errRenewalPriceSkipped)
		require.NotErrorIs(t, err, domain.ErrInternal,
			"每 tick 都会走到这里：报 ErrInternal 会让 /ops 的 failures 永远在涨")
	})

	t.Run("套餐行消失 ⇒ 用锁定价继续续费", func(t *testing.T) {
		w, _ := newWorker(t)
		sub := &domain.Subscription{ID: 7, PlanID: 999, Price: 6_000}
		price, err := w.renewalPrice(ctx, sub)
		require.NoError(t, err)
		require.EqualValues(t, 6_000, price, "目录缺失不得让自动续费面停摆")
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

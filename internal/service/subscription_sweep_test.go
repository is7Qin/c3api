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
	"sync"
	"testing"
	"time"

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

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// GET /ops/workers 真实 PG 端到端（spec 2026-08-11 验收：各 worker 指标与真实
// 状态一致断言——pending 增长、落盘计数、retention DROP 分区数、注册表 Status
// 同步；typed struct 断言；admin 鉴权）。
//
//	先导出 PG 测试 DSN（见 pgtest 包文档）
//	  go test ./cmd/server/ -run TestOpsWorkersPG -v
//
// 每测试克隆一个私有数据库（pgtest.Clone，隔离粒度 = database，取自迁移模板）。
// 未设置 PG 测试 DSN → t.Skip。

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	jwtauth "github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/proxy"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/server"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/snapshot"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	"github.com/is7qin/c3api/internal/usage"

	// Registers pgtest's repository-dependent hooks.
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

//go:fix inline
func ptrI64(v int64) *int64 { return new(v) }

// opsAdminUsers 静态快照 provider：任意 user 恒 platform_admin/active（ops 用例
// 只需通过 /api/admin 组鉴权）。
type opsAdminUsers struct{}

func (opsAdminUsers) UserSnapshot(int64) (domain.UserSnapshot, bool) {
	return domain.UserSnapshot{Status: domain.UserStatusActive, Role: domain.RolePlatformAdmin}, true
}

func (opsAdminUsers) AuthenticateManagement(*http.Request) (domain.ManagementKeyMeta, bool) {
	return domain.ManagementKeyMeta{}, false
}

func newOpsPGRepos(t *testing.T) (*repository.Repository, *pgxpool.Pool) {
	t.Helper()
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(ctx, entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return repos, pool
}

// opsUsageLogPartitionSet 当前 schema 下 usage_logs 的分区名集合。取数口径与
// 生产 PartitionRepo.tablePartitionNames 一致（pg_inherits 取子表，不含父表
// 自身），retention 断言用它算 before/after 的真实差集：pgtest 模板库只在
// schema 变化时重建，永久携带建库当日的 usage_logs 日分区（pgtest.go:138-141），
// 这些分区同样老于 cutoff，会被真实 DROP——DROP 数量因此不可硬编码。
func opsUsageLogPartitionSet(t *testing.T, ctx context.Context, pool *pgxpool.Pool) map[string]struct{} {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_inherits i ON i.inhrelid = c.oid JOIN pg_class p ON p.oid = i.inhparent JOIN pg_namespace n ON n.oid = c.relnamespace WHERE p.relname = 'usage_logs' AND n.nspname = current_schema()`)
	require.NoError(t, err)
	defer rows.Close()
	names := make(map[string]struct{})
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names[name] = struct{}{}
	}
	require.NoError(t, rows.Err())
	return names
}

// TestOpsWorkersPG 端到端：真实 PG 上装配代表性 worker（usage/errlog/
// retention/rule-engine/scheduler）+ 快照注册表，经 /ops/workers 断言各指标
// 与真实状态一致。
func TestOpsWorkersPG(t *testing.T) {
	repos, pool := newOpsPGRepos(t)
	ctx := context.Background()

	// 三表分区 bootstrap（插入/retention 前置；与 main 装配序一致）。
	now := time.Now()
	require.NoError(t, repos.EnsureUsageLogPartitioned(ctx, now))
	require.NoError(t, repos.EnsureErrLogPartitioned(ctx, now))
	require.NoError(t, repos.EnsureUsageStatsPartitioned(ctx, now))
	require.NoError(t, repos.EnsureUsageEntityStatsPartitioned(ctx, now))

	// --- 种子数据（注册表 ReloadAll 首刷全部可见） ---
	u, err := repos.CreateUser(ctx, &domain.User{
		Email: "ops@example.com", PasswordHash: "bcrypt-hash",
		Role: domain.RoleUser, Status: domain.UserStatusActive, MaxConcurrency: 8,
		Balance: 123_456,
	})
	require.NoError(t, err)
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "ops-g", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	tpl, err := repos.CreateTemplate(ctx, &domain.Template{
		Name: "ops-t", BaseURL: "http://upstream.example.com", CredentialType: credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		Models:           []string{"gpt-4o"},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	acc, err := repos.CreateAccount(ctx, &domain.Account{
		Name: "ops-acc", TemplateID: tpl.ID, UpstreamKey: "sk-upstream",
		MaxConcurrency: 4, Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, repos.SetAccountGroups(ctx, acc.ID, []int64{g.ID}))
	_, err = repos.CreateKey(ctx, &domain.Key{
		UserID: u.ID, GroupID: g.ID, Name: "k-ops",
		KeyRaw: "ck-ops-1",
		Status: domain.KeyStatusActive, MaxConcurrency: 8, Quota: 1_000_000,
	})
	require.NoError(t, err)
	_, err = repos.UpsertPriceEntryManual(ctx, &repository.PriceEntryManual{
		Model: "gpt-4o", Mode: domain.PriceModeToken, InputPerM: new(int64(250_000)), OutputPerM: new(int64(1_000_000)),
	})
	require.NoError(t, err)

	// --- 构造链（与 main 装配序一致：模块构造零 reload——单一入口） ---
	ruleEngine := rule.New(rule.Config{}, repos.Rules, nil, nil, nil)
	sched := scheduler.New(scheduler.Config{
		SyncInterval: time.Hour,
	}, repos.Groups, ruleEngine, nil, nil, nil, nil)
	auth := proxy.NewAuth(repos.Keys, repos.Users, nil, nil, true)
	balances := billing.NewBalances(repos, nil)
	svc := service.New(service.Deps{Store: repos, Scheduler: sched, Invalidate: service.NopInvalidator{}, Publisher: nil, RuleReload: ruleEngine, Auth: auth, Log: nil, EmailCodeStore: testEmailCodes})
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour,
	}, repos.Usages, nil)
	errlogW := usage.NewErrLogWorker(usage.ErrLogConfig{
		QueueSize: 100, ExemptQueueSize: 100, BatchSize: 10, FlushInterval: 20 * time.Millisecond,
	}, repos.ErrLogs, nil)
	statsAgg := usage.NewStatsAgg(usage.StatsAggConfig{Interval: 20 * time.Millisecond, Lag: 50 * time.Millisecond}, repos.Stats, nil)
	retention := usage.NewRetention(usage.RetentionConfig{
		LogRetentionDays: 1, ErrLogRetentionDays: 0, StatsRetentionDays: 0, TickerInterval: time.Hour,
		// 路由观测保留打开：兜底观测面（A17）只在配置了观测保留期时才成立。
		RoutingObservationRetentionDays: 7,
	}, repos, nil)

	reg := snapshot.New()
	for _, s := range []snapshot.Snapshot{
		authSnapshot{auth}, schedSnapshot{sched}, ruleSnapshot{ruleEngine},
		pricingSnapshot{svc}, balanceSnapshot{balances},
	} {
		require.NoError(t, reg.Register(s))
	}
	require.Empty(t, reg.ReloadAll(ctx), "五路快照首刷全部成功")

	// --- 1) usage pending 增长：不 Start（无 flush），Record 5 条 → 指标 5 ---
	base := time.Now().UTC().Truncate(time.Hour)
	for i := range 5 {
		rec.Record(&domain.UsageLog{
			RequestID: fmt.Sprintf("ops-%d", i), UserID: u.ID, Model: "gpt-4o",
			Format: domain.FormatOpenAIChat, StatusCode: 200, ErrorType: domain.ErrNone,
			TotalTokens: 10, Cost: 1, CreatedAt: base,
		})
	}
	require.Equal(t, int64(5), rec.Stats().(usage.RecorderStats).PendingLogs, "pending 与 Record 累计一致")

	// --- 2) errlog 落盘计数 = 真实行数：Start + 投递 2 条 → 落盘 2 ---
	require.NoError(t, errlogW.Start(ctx))
	errlogW.EnqueueRejected(&domain.UsageLog{
		RequestID: "ops-rej", UserID: u.ID, Model: "gpt-4o", Format: domain.FormatOpenAIChat,
		StatusCode: 429, ErrorType: domain.Err429, CreatedAt: time.Now(),
	})
	errlogW.EnqueueError(&domain.UsageLog{
		RequestID: "ops-err", UserID: u.ID, Model: "gpt-4o", Format: domain.FormatOpenAIChat,
		StatusCode: 502, ErrorType: domain.Err5xx, CreatedAt: time.Now(),
	})
	require.Eventually(t, func() bool { return errlogW.Inserted() == 2 },
		10*time.Second, 10*time.Millisecond, "errlog 周期 flush 落盘")

	// --- 3) retention：预建 2 天前分区 → 启动巡检 DROP 过期分区。断言用
	// before/after 真实分区差集，不硬编码数量：pgtest 模板库只在 schema 变化
	// 时重建，永久携带建库当日的 usage_logs 日分区（pgtest.go:138-141），它们
	// 同样老于 cutoff=now-1day、会被真实 DROP——硬编码「1」必然随日期失败。
	stale := now.AddDate(0, 0, -2)
	require.NoError(t, repos.EnsureUsageLogPartitions(ctx, stale, stale))
	// 路由事实表分区：兜底观测（A17）必须有真实分区可观测。必须先建父表 + 当日
	// 分区——EnsureRoutingFactPartitions 对「父表缺失」是**静默跳过**
	// （isMissingObject 分支，见 partition.go），只调它会既不报错也不建分区。
	// 再补建 day-2..today；它们都在观测保留 cutoff（now-7d）内，巡检不会 DROP。
	require.NoError(t, repos.Partitions.EnsureRoutingPartitions(ctx, now))
	require.NoError(t, repos.EnsureRoutingFactPartitions(ctx, stale, now))
	before := opsUsageLogPartitionSet(t, ctx, pool)
	require.NoError(t, retention.Start(ctx))
	require.Eventually(t, func() bool {
		return retention.Stats().(usage.RetentionWorkerStats).LastPatrolUnixMs > 0
	}, 10*time.Second, 10*time.Millisecond, "启动即巡检")
	rst := retention.Stats().(usage.RetentionWorkerStats)
	after := opsUsageLogPartitionSet(t, ctx, pool)
	t.Logf("usage_logs 分区 before=%v after=%v", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	require.Subset(t, before, after, "巡检只 DROP 过期分区：after 必须是 before 的子集")
	require.Equal(t, int64(len(before)-len(after)), rst.LastDroppedLogPartitions, "DROP 计数 = before/after 真实分区差集")
	require.Contains(t, after, "usage_logs_"+now.UTC().Format("20060102"), "当日分区在保留期内，不得 DROP")
	require.NotContains(t, after, "usage_logs_"+stale.UTC().Format("20060102"), "夹具自建的过期分区必须 DROP")
	require.Zero(t, rst.LastBlockedLogPartitions, "夹具无未确认资金事件，不该被屏障挡下")

	// --- 4) /api/admin/ops/workers 端点：typed struct 断言 + 指标与真实状态一致 ---
	// （并入管理面：路由由契约 chi-server 生成，走 /admin 组鉴权）
	opsWorkers := []handler.StatsProvider{ruleEngine, sched, rec, errlogW, retention, statsAgg}
	ah := handler.New(nil, handler.OpsOptions{
		Workers:   opsWorkers,
		Snapshots: func() []handler.SnapshotState { return snapshotStates(reg.Status()) },
	})
	iss := jwtauth.NewIssuer("ops-pg-test-secret")
	adminJWT, err := iss.Issue(1, "admin@example.com", string(domain.RolePlatformAdmin), 0)
	require.NoError(t, err)
	srv := server.NewServer(server.Options{
		JWTIssuer:    iss,
		Auth:         opsAdminUsers{},
		AdminHandler: ah.Router(),
	})

	// 非 admin → 401。
	req := httptest.NewRequest(http.MethodGet, "/api/admin/ops/workers", nil)
	recw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recw, req)
	require.Equal(t, http.StatusUnauthorized, recw.Code, "非 admin 401")

	// stats-agg：启动即聚合（首轮初始化 watermark + 空窗口聚合）。观测与真实
	// 一致性比对需确定性：GET 前 cancel 停摆 + 表值冻结（20ms 周期不停则 GET
	// 快照与读表间可能推进一轮），再 GET → 响应值 == 表值。
	saggCtx, cancelStatsAgg := context.WithCancel(context.Background())
	t.Cleanup(cancelStatsAgg)
	require.NoError(t, statsAgg.Start(saggCtx))
	require.Eventually(t, func() bool {
		return statsAgg.Stats().(usage.StatsAggWorkerStats).LastDurationMs > 0
	}, 10*time.Second, 10*time.Millisecond, "首轮聚合轮完成（含耗时观测）")
	cancelStatsAgg()
	// 停摆后等**两个来源同步**，不是等表自己冻结：内存观测（/ops 快照）与
	// stats_agg_watermark 表由同一轮聚合先后更新（先写表、再发布统计），所以
	// 仅比对"表两次读数相等"抓不到"最后一轮已经写完表、还没发布内存值"这个
	// 中间态——本门此前因此在整轮测试里偶发失败（实测 41ms 偏差），单跑却全绿。
	// 判据改成"内存观测 == 表值"：它才是下面 /ops 断言真正依赖的不变量。
	require.Eventually(t, func() bool {
		wm, err := repos.Stats.LoadStatsAggWatermark(ctx)
		if err != nil {
			return false
		}
		st, ok := statsAgg.Stats().(usage.StatsAggWorkerStats)
		return ok && st.WatermarkUnixMs == wm.UnixMilli()
	}, 10*time.Second, 20*time.Millisecond, "worker 已停摆且内存观测与表值一致")
	require.Eventually(t, func() bool {
		wm1, err1 := repos.Stats.LoadStatsAggWatermark(ctx)
		time.Sleep(50 * time.Millisecond)
		wm2, err2 := repos.Stats.LoadStatsAggWatermark(ctx)
		return err1 == nil && err2 == nil && wm1.Equal(wm2)
	}, 10*time.Second, 20*time.Millisecond, "水表已冻结（无在途轮次）")
	wm, err := repos.Stats.LoadStatsAggWatermark(ctx)
	require.NoError(t, err)
	require.False(t, wm.IsZero(), "watermark 已初始化（首轮聚合推进）")

	// admin → 200 + typed struct 解码断言。
	req = httptest.NewRequest(http.MethodGet, "/api/admin/ops/workers", nil)
	req.Header.Set("Authorization", "Bearer "+adminJWT)
	recw = httptest.NewRecorder()
	srv.Handler().ServeHTTP(recw, req)
	require.Equal(t, http.StatusOK, recw.Code)
	var resp handler.WorkersResponse
	require.NoError(t, json.Unmarshal(recw.Body.Bytes(), &resp))
	require.Len(t, resp.Workers, 6)

	got := map[string]map[string]any{}
	for _, w := range resp.Workers {
		got[w.Name] = w.Stats.(map[string]any)
	}
	// 观测面 == worker 真实值（不硬编码：DROP 数量取决于模板库带进来的历史分区）。
	rstLive := retention.Stats().(usage.RetentionWorkerStats)
	require.Equal(t, float64(5), got["usage"]["pending_logs"], "usage pending 与真实一致")
	require.Equal(t, float64(2), got["errlog"]["inserted"], "errlog 落盘计数与真实一致")
	require.NotZero(t, got["retention"]["last_patrol_unix_ms"], "retention 巡检时刻已记")
	require.Equal(t, float64(rstLive.LastDroppedLogPartitions), got["retention"]["last_dropped_log_partitions"], "DROP 分区数 = worker 真实值")
	// A17 保留期兜底：/ops 必须能读到路由事实表的分区数与最老分区时刻，且与库内
	// 真实值一致。这是「保留 worker 停摆 ⇒ 分区静默无界增长」的唯一观测面。
	// 分表值（quality/flow）、快照行数、无名分区数、stale 标记、路由 DROP 计数与
	// 观测保留天数同样逐一 cross-check——聚合只告警，分表才定位。
	wantStats, err := repos.RoutingFactPartitionStats(ctx)
	require.NoError(t, err)
	require.Greater(t, wantStats.Count, 0, "夹具必须真的建出了路由分区（否则断言无意义）")
	require.False(t, wantStats.Oldest.IsZero(), "夹具的最老分区必须非零")
	gotRetention := got["retention"]
	require.Equal(t, float64(wantStats.Count), gotRetention["partition_count"], "/ops 分区数 = 库内真实值")
	require.Equal(t, float64(wantStats.Oldest.UnixMilli()), gotRetention["oldest_partition_unix_ms"], "/ops 最老分区 = 库内真实值")
	require.Equal(t, float64(wantStats.QualityCount), gotRetention["quality_partition_count"], "/ops quality 分区数 = 库内真实值")
	require.Equal(t, float64(wantStats.QualityOldest.UnixMilli()), gotRetention["quality_oldest_partition_unix_ms"], "/ops quality 最老分区 = 库内真实值")
	require.Equal(t, float64(wantStats.FlowCount), gotRetention["flow_partition_count"], "/ops flow 分区数 = 库内真实值")
	require.Equal(t, float64(wantStats.FlowOldest.UnixMilli()), gotRetention["flow_oldest_partition_unix_ms"], "/ops flow 最老分区 = 库内真实值")
	require.Equal(t, float64(wantStats.SnapshotRows), gotRetention["snapshot_state_rows"], "/ops 快照行数 = 库内真实值")
	require.Equal(t, float64(wantStats.UndatedCount), gotRetention["undated_partition_count"], "/ops 无名分区数 = 库内真实值")
	require.Equal(t, false, gotRetention["partition_stats_stale"], "成功巡检后 stale 必须为 false")
	require.Equal(t, float64(7), gotRetention["routing_observation_retention_days"], "/ops 观测保留天数 = 装配值")
	require.Equal(t, float64(rstLive.LastDroppedRoutingQualityParts), gotRetention["last_dropped_routing_quality_partitions"], "/ops quality DROP 计数 = worker 真实值")
	require.Equal(t, float64(rstLive.LastDroppedRoutingFlowParts), gotRetention["last_dropped_routing_flow_partitions"], "/ops flow DROP 计数 = worker 真实值")
	require.Equal(t, float64(1), got["scheduler"]["compile_cap"], "scheduler 编译道信号 cap=1（trailing-edge 合并）")
	require.NotZero(t, got["rule-engine"]["queue_cap"].(float64))
	// stats-agg 观测（spec 2026-08-14 §6）：watermark 与 stats_agg_watermark
	// 表真实值一致（停摆冻结后 GET 的快照值 == 读表值——见上文前置比对）；
	// 上轮耗时已观测（首轮聚合完成必有耗时）。
	require.Equal(t, float64(wm.UnixMilli()), got["stats-agg"]["watermark_unix_ms"], "watermark 观测 = stats_agg_watermark 表真实值")
	require.Positive(t, got["stats-agg"]["last_duration_ms"].(float64), "上轮耗时已观测")

	// 快照区 Status 同步：5 条、全部已首刷、无错误。
	require.Len(t, resp.Snapshots, 5)
	for _, s := range resp.Snapshots {
		require.False(t, s.LastReload.IsZero(), "%s 已首刷", s.Name)
		require.Empty(t, s.LastError, "%s 首刷无错误", s.Name)
	}
	require.False(t, resp.GeneratedAt.IsZero())

	// --- 5) 指标回检真实 DB：err_logs 恰 2 行；rec.Close 排空 → usage_logs
	// 恰 5 行（pending 归零 = 真实落库）。过期分区是否真的消失已由上面的
	// before/after 差集断言（同一取数口径）覆盖。 ---
	countRows := func(table string) int {
		var n int
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		return n
	}
	require.Equal(t, 2, countRows("err_logs"), "inserted 指标 = err_logs 真实行数")

	require.NoError(t, rec.Close(ctx), "rec.Close 真实排空 pending")
	require.Zero(t, rec.Stats().(usage.RecorderStats).PendingLogs, "排空后 pending 归零")
	require.Equal(t, 5, countRows("usage_logs"), "usage_logs 真实行数 = 5（pending → 落库）")
}

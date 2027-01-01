// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"

	// Registers pgtest's repository-dependent hooks.
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// /api/admin/overview + /api/admin/users-top 真实 PG 测试（spec 2026-08-14）：
// summary/trend 走 usage_stats 真实分区表 SQL 侧聚合（COPY 两阶段种子）；
// resources/email 走真实表；accounts/err_top 走 stub 调度器快照（与
// ListAccountViews 同源接口，确定性断言）；alerts/在途走 OpsOptions 注入面。
// 基座同 handler_pricing_test：独立 schema + NewWithPG（pool 注入——聚合
// 查询与 Upsert 均需池）+ 分区 bootstrap 后预建种子日期区间分区。

// overviewPGTestDB 打开真实 PG（测试私有 clone）+ 分区基座（三表 bootstrap +
// 种子区间日分区预建），返回仓库。
func overviewPGTestDB(t *testing.T, seedFrom, seedUntil time.Time) *repository.Repository {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	ctx := context.Background()
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(t.Context(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	require.NoError(t, repos.EnsureUsageStatsPartitioned(ctx, time.Now()))
	require.NoError(t, repos.EnsureUsageStatsPartitions(ctx, seedFrom, seedUntil))
	// v2.2：AggregateRange 双表事务连带写 usage_entity_stats——bootstrap 必须同步
	// 建表+分区，否则聚合落盘撞 42P01。
	require.NoError(t, repos.EnsureUsageEntityStatsPartitioned(ctx, time.Now()))
	require.NoError(t, repos.EnsureUsageEntityStatsPartitions(ctx, seedFrom, seedUntil))
	return repos
}

// overviewBucket 构造小时桶（UTC 对齐；cost 毫分；v2 瘦身后仅 group/model 维度）。
func overviewBucket(bt time.Time, groupID int64, req, errs, in, out, total, cache, cost int64) *domain.StatBucket {
	return &domain.StatBucket{
		BucketTime: bt, GroupID: groupID,
		Model:        "gpt-4o",
		RequestCount: req, ErrorCount: errs, InputTokens: in, OutputTokens: out,
		TotalTokens: total, CacheReadTokens: cache, CacheCreationTokens: 0,
		Cost: cost,
	}
}

// overviewSeedBuckets 逐桶 AggregateRange 种子（spec 2026-08-14 覆盖语义单写
// 者：usage_stats 只由聚合写入面落盘，旧 Upsert 已删）：DELETE 范围 = 单桶小时
// 区间，watermark 推进 bt+30m——等价旧一次性种子语义。
func overviewSeedBuckets(t *testing.T, repos *repository.Repository, buckets ...*domain.StatBucket) {
	t.Helper()
	for _, b := range buckets {
		require.NoError(t, repos.Stats.AggregateRange(context.Background(),
			b.BucketTime, b.BucketTime.Add(time.Hour), b.BucketTime.Add(30*time.Minute),
			[]*domain.StatBucket{b}, nil, nil))
	}
}

// stubSched 可配置运行时快照（overview accounts/err_top 确定性断言）。
type stubSched struct{ rt []scheduler.AccountRuntime }

func (s stubSched) Runtime(id int64) (scheduler.RuntimeInfo, bool) {
	for _, rt := range s.rt {
		if rt.AccountID == id {
			return scheduler.RuntimeInfo{Concurrency: rt.Concurrency, ErrRate: rt.ErrRate, ErrCount: rt.ErrCount}, true
		}
	}
	return scheduler.RuntimeInfo{}, false
}
func (s stubSched) Runtimes() []scheduler.AccountRuntime { return s.rt }

// countingStore 统计聚合入口（SQL 聚合/资源计数/email 查询）——缓存命中断言
// 用：TTL 内二次调用应零聚合（statAggs/emailCalls 不变）。
type countingStore struct {
	service.Store
	statAggs   atomic.Int64 // SummarizeStats + ScanStatsDays + CountOverviewResources
	emailCalls atomic.Int64 // ListUserEmails
	onEmail    func([]int64)
}

func (c *countingStore) SummarizeStatsCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*repository.StatSummary, error) {
	c.statAggs.Add(1)
	return c.Store.SummarizeStatsCube(ctx, from, to, groupID, zone)
}
func (c *countingStore) SummarizeStatsRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*repository.StatSummary, error) {
	c.statAggs.Add(1)
	return c.Store.SummarizeStatsRaw(ctx, from, to, groupID, zone)
}
func (c *countingStore) ScanStatsDaysCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*repository.StatDayAgg, error) {
	c.statAggs.Add(1)
	return c.Store.ScanStatsDaysCube(ctx, from, to, groupID, zone)
}
func (c *countingStore) ScanStatsDaysRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*repository.StatDayAgg, error) {
	c.statAggs.Add(1)
	return c.Store.ScanStatsDaysRaw(ctx, from, to, groupID, zone)
}
func (c *countingStore) CountOverviewResources(ctx context.Context) (*repository.OverviewResourceCounts, error) {
	c.statAggs.Add(1)
	return c.Store.CountOverviewResources(ctx)
}
func (c *countingStore) ListUserEmails(ctx context.Context, ids []int64) (map[int64]string, error) {
	c.emailCalls.Add(1)
	if c.onEmail != nil {
		c.onEmail(ids)
	}
	return c.Store.ListUserEmails(ctx, ids)
}

// overviewPGRouter 真实 PG + 契约路由（admin token 中间件；count 可为 nil）。
func overviewPGRouter(t *testing.T, st service.Store, sched service.RuntimeProvider, opts OpsOptions) (*AdminAPI, func(method, path string) *httptest.ResponseRecorder) {
	t.Helper()
	svc := service.New(service.Deps{Store: st, Scheduler: sched, Invalidate: service.NopInvalidator{}, Publisher: nil, RuleReload: nil, Auth: &fakeKeys{}, Log: nil, EmailCodeStore: testEmailCodes})
	h := New(svc, opts)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler { // admin token 中间件
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer admin-tok" {
				httpface.WriteErr(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Mount("/", h.Router())
	return h, func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer admin-tok")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
}

// seedUsersPG 建 N 个用户（email u{i}@x.test）。
func seedUsersPG(t *testing.T, repos *repository.Repository, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		_, err := repos.Users.CreateUser(context.Background(), &domain.User{
			Email: fmt.Sprintf("u%d@x.test", i), PasswordHash: "h", Role: domain.RoleUser,
			Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
	}
}

func TestPGOverviewSummaryAndTrend(t *testing.T) {
	now := time.Now().UTC()
	day0 := now.Truncate(24 * time.Hour)
	repos := overviewPGTestDB(t, day0.Add(-3*24*time.Hour), day0.Add(24*time.Hour))
	ctx := context.Background()
	// 今日 2 桶（03:00 / 05:00 UTC）+ 前两日各 1 桶（已知值断言聚合）。TTFT/
	// call_count：今日两桶各带 5 次调用 TTFT——合并直方图 {3,5,2,0,…} N=10：
	// avg=(250+450)/10=70、max=200、p50: rank5 → 桶1 内 50+2/5×50=70、
	// p90: rank9 → 桶2 内 100+1/2×100=150、p95/p99: rank10 → 200
	b1 := overviewBucket(day0.Add(3*time.Hour), 7, 10, 2, 100, 50, 150, 20, 1_000_000_000) // $1.00
	b1.RawCost = 2_500_000_000                                                             // $2.50（raw 口径独立于 cost）
	b1.CallCount = 5
	b1.TTFTTotalMS = 250
	b1.TTFTCount = 5
	b1.TTFTMaxMS = 120
	b1.TTFTHist = []int64{3, 2, 0, 0, 0, 0, 0, 0, 0, 0}
	b2 := overviewBucket(day0.Add(5*time.Hour), 7, 5, 1, 50, 25, 75, 10, 500_000_000) // $0.50
	b2.RawCost = 1_500_000_000                                                        // $1.50
	b2.CallCount = 5
	b2.TTFTTotalMS = 450
	b2.TTFTCount = 5
	b2.TTFTMaxMS = 200
	b2.TTFTHist = []int64{0, 3, 2, 0, 0, 0, 0, 0, 0, 0}
	b3 := overviewBucket(day0.Add(-21*time.Hour), 7, 20, 3, 200, 100, 300, 0, 2_000_000_000) // $2.00
	b3.RawCost = 4_000_000_000                                                               // $4.00
	b4 := overviewBucket(day0.Add(-45*time.Hour), 7, 30, 0, 300, 150, 450, 0, 3_000_000_000) // $3.00
	b4.RawCost = 6_000_000_000                                                               // $6.00
	overviewSeedBuckets(t, repos, b1, b2, b3, b4)
	// 资源计数种子：1 模板 + 1 组 + 2 用户（软删模板不计）
	_, err := repos.Client.Template.Create().SetName("t1").SetBaseURL("https://upstream.example").
		SetSupportedFormats([]string{"openai-chat"}).SetModels([]string{"gpt-4o"}).
		SetFormatModels(map[string][]string{}).SetModelMapping(map[string]domain.ModelMappingEntry{}).Save(ctx)
	require.NoError(t, err)
	_, err = repos.Client.Group.Create().SetName("g1").Save(ctx)
	require.NoError(t, err)
	seedUsersPG(t, repos, 2)

	sched := stubSched{rt: []scheduler.AccountRuntime{
		{AccountID: 1, Name: "account-01", Status: domain.StatusActive, Enabled: true, MaxConcurrency: 20, Concurrency: 3, ErrRate: 0.05, ErrCount: 12},
		{AccountID: 2, Name: "account-02", Status: domain.StatusDisabled, Enabled: true, MaxConcurrency: 10, Concurrency: 1, ErrRate: 0.02, ErrCount: 5},
		{AccountID: 3, Name: "account-03", Status: domain.StatusActive, Enabled: false, MaxConcurrency: 5, Concurrency: 0, ErrRate: 0, ErrCount: 0},
		{AccountID: 4, Name: "account-04", Status: domain.StatusDisabled, Enabled: false, MaxConcurrency: 8, Concurrency: 0, ErrRate: 0.09, ErrCount: 3},
	}}
	h, router := overviewPGRouter(t, repos, sched, OpsOptions{
		Inflight: func(context.Context) domain.InflightSnapshot {
			return domain.NewInflightSnapshot(1, now.Add(2*time.Second), domain.InflightComplete, nil, map[int64]int64{1: 5, 2: 2}, nil)
		},
		BillingAlerts: func() BillingAlerts { return BillingAlerts{LagMs: 12345, UnbilledRows: 123, QuarantinedRows: 2} },
	})
	h.now = func() time.Time { return now }

	w := router("GET", "/api/admin/overview")
	require.Equal(t, http.StatusOK, w.Code)
	var resp OverviewResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

	// summary：今日两桶聚合（单位 → USD /1e9；err_rate = errors/requests）
	require.Equal(t, int64(15), resp.Summary.Requests)
	require.Equal(t, int64(3), resp.Summary.Errors)
	require.InDelta(t, 0.2, resp.Summary.ErrRate, 1e-9)
	require.InDelta(t, 1.5, resp.Summary.CostUsd, 1e-9) // (1e9+5e8)/1e9
	require.InDelta(t, 4.0, resp.Summary.RawCostUsd, 1e-9, "(2.5e9+1.5e9)/1e9——raw 独立口径")
	require.Equal(t, int64(150), resp.Summary.InputTokens)
	require.Equal(t, int64(75), resp.Summary.OutputTokens)
	require.Equal(t, int64(225), resp.Summary.TotalTokens)
	require.Equal(t, int64(30), resp.Summary.CacheReadTokens)
	// TTFT/call_count（spec 2026-08-14 §5）：均值查询侧 Go 除；分位 = 直方图
	// 桶内线性插值（nearest-rank）
	require.Equal(t, int64(10), resp.Summary.CallCount, "call_count = 按次调用合计")
	require.InDelta(t, 70.0, resp.Summary.TtftAvgMs, 1e-9, "(250+450)/10")
	require.Equal(t, int64(200), resp.Summary.TtftMaxMs)
	require.Equal(t, int64(70), resp.Summary.TtftP50Ms)
	require.Equal(t, int64(150), resp.Summary.TtftP90Ms)
	require.Equal(t, int64(200), resp.Summary.TtftP95Ms)
	require.Equal(t, int64(200), resp.Summary.TtftP99Ms)

	// trend：3 个日桶（含今日），升序，值 = 各日聚合（Date 类型序列化 YYYY-MM-DD）
	require.Len(t, resp.Trend, 3)
	require.Equal(t, day0.Add(-2*24*time.Hour).Format("2006-01-02"), resp.Trend[0].Date.Format("2006-01-02"))
	require.Equal(t, int64(30), resp.Trend[0].Requests)
	require.Equal(t, int64(0), resp.Trend[0].Errors)
	require.InDelta(t, 3.0, resp.Trend[0].CostUsd, 1e-9)
	require.InDelta(t, 6.0, resp.Trend[0].RawCostUsd, 1e-9, "日桶 raw 聚合（6e9/1e9）")
	require.Equal(t, int64(450), resp.Trend[0].Tokens)
	require.Zero(t, resp.Trend[0].CallCount, "无 TTFT 数据日 call_count 0")
	require.Zero(t, resp.Trend[0].TtftAvgMs)
	require.Equal(t, day0.Add(-1*24*time.Hour).Format("2006-01-02"), resp.Trend[1].Date.Format("2006-01-02"))
	require.Equal(t, int64(20), resp.Trend[1].Requests)
	require.Equal(t, int64(3), resp.Trend[1].Errors)
	require.InDelta(t, 2.0, resp.Trend[1].CostUsd, 1e-9)
	require.InDelta(t, 4.0, resp.Trend[1].RawCostUsd, 1e-9, "日桶 raw 聚合（4e9/1e9）")
	require.Equal(t, day0.Format("2006-01-02"), resp.Trend[2].Date.Format("2006-01-02"))
	require.Equal(t, int64(15), resp.Trend[2].Requests)
	require.InDelta(t, 1.5, resp.Trend[2].CostUsd, 1e-9)
	require.InDelta(t, 4.0, resp.Trend[2].RawCostUsd, 1e-9, "今日两桶 raw 合并（2.5e9+1.5e9）/1e9")
	require.Equal(t, int64(225), resp.Trend[2].Tokens)
	require.Equal(t, int64(10), resp.Trend[2].CallCount, "今日趋势 call_count")
	require.InDelta(t, 70.0, resp.Trend[2].TtftAvgMs, 1e-9)

	// accounts：两轴三桶分布 + 水位（concurrency / max_concurrency 合计，全量）
	require.Equal(t, 1, resp.Accounts.Active)
	require.Equal(t, 1, resp.Accounts.Failed)
	require.Equal(t, 2, resp.Accounts.Disabled)
	// 完备性不变量：三桶互斥完备，求和 == 快照（已分组账号）条数
	require.Equal(t, len(sched.rt), resp.Accounts.Active+resp.Accounts.Failed+resp.Accounts.Disabled)
	require.Equal(t, "complete", string(resp.Accounts.InflightStatus))
	require.Equal(t, int64(7), resp.Accounts.Concurrency, "集群在途数，不是本机 3+1")
	require.Equal(t, 43, resp.Accounts.MaxConcurrency)

	// err_top：账号维度 err_rate 降序 Top5（0 率账号排除；name = 账号名）
	require.Len(t, resp.ErrTop, 3)
	require.Equal(t, "account-04", resp.ErrTop[0].Name)
	require.InDelta(t, 0.09, resp.ErrTop[0].ErrRate, 1e-9)
	require.Equal(t, 3, resp.ErrTop[0].ErrCount)
	require.Equal(t, "account-01", resp.ErrTop[1].Name)
	require.Equal(t, "account-02", resp.ErrTop[2].Name)

	// resources：模板/组/用户计数（软删模板不计——本测试无软删）
	require.Equal(t, 1, resp.Resources.Templates)
	require.Equal(t, 1, resp.Resources.Groups)
	require.Equal(t, 2, resp.Resources.Users)

	// alerts：billing 注入面直出（lag 族三真值逐字段映射）
	require.Equal(t, int64(12345), resp.Alerts.BillingLagMs)
	require.Equal(t, int64(123), resp.Alerts.BillingUnbilledRows)
	require.Equal(t, int64(2), resp.Alerts.BillingQuarantinedRows)
}

func TestPGOverviewTrendDaysParamAndClamp(t *testing.T) {
	now := time.Now().UTC()
	day0 := now.Truncate(24 * time.Hour)
	repos := overviewPGTestDB(t, day0.Add(-3*24*time.Hour), day0.Add(24*time.Hour))
	overviewSeedBuckets(t, repos,
		overviewBucket(day0.Add(3*time.Hour), 7, 10, 2, 100, 50, 150, 20, 1_000_000_000),
		overviewBucket(day0.Add(-21*time.Hour), 7, 20, 3, 200, 100, 300, 0, 2_000_000_000),
		overviewBucket(day0.Add(-45*time.Hour), 7, 30, 0, 300, 150, 450, 0, 3_000_000_000),
	)
	_, router := overviewPGRouter(t, repos, stubSched{}, OpsOptions{})

	// 缺省 days=7 → 3 桶全含
	w := router("GET", "/api/admin/overview")
	var resp OverviewResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Trend, 3)

	// days=2 → 仅近两日（今日 + 昨日）
	w = router("GET", "/api/admin/overview?days=2")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Trend, 2)
	require.Equal(t, day0.Add(-24*time.Hour).Format("2006-01-02"), resp.Trend[0].Date.Format("2006-01-02"))

	// days=999 → 钳制 30（数据仅 3 日，不报错）
	w = router("GET", "/api/admin/overview?days=999")
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Trend, 3)

	// days=0（非法值）→ 回落缺省 7（同 GetStats 非法 granularity 回落 day）
	w = router("GET", "/api/admin/overview?days=0")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Trend, 3)
}

func TestPGOverviewGroupFilter(t *testing.T) {
	now := time.Now().UTC()
	day0 := now.Truncate(24 * time.Hour)
	repos := overviewPGTestDB(t, day0.Add(-24*time.Hour), day0.Add(24*time.Hour))
	overviewSeedBuckets(t, repos,
		overviewBucket(day0.Add(3*time.Hour), 7, 10, 1, 100, 50, 150, 0, 1_000_000_000),
		overviewBucket(day0.Add(4*time.Hour), 8, 99, 9, 990, 990, 1980, 0, 9_000_000_000),
		overviewBucket(day0.Add(-21*time.Hour), 8, 5, 0, 50, 50, 100, 0, 50_000),
	)
	_, router := overviewPGRouter(t, repos, stubSched{}, OpsOptions{})

	// 全局：今日 = 10+99
	w := router("GET", "/api/admin/overview")
	var resp OverviewResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, int64(109), resp.Summary.Requests)
	require.Len(t, resp.Trend, 2)

	// group_id=7：仅组 7（今日 10；趋势仅今日桶）
	w = router("GET", "/api/admin/overview?group_id=7")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, int64(10), resp.Summary.Requests)
	require.Len(t, resp.Trend, 1)

	// group_id=8：仅组 8（今日 99；趋势 2 桶——组 8 有昨日+今日）
	w = router("GET", "/api/admin/overview?group_id=8")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, int64(99), resp.Summary.Requests)
	require.Len(t, resp.Trend, 2)

	// group_id=404：无数据 → 全零（字段恒存在）
	w = router("GET", "/api/admin/overview?group_id=404")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, int64(0), resp.Summary.Requests)
	require.InDelta(t, 0.0, resp.Summary.CostUsd, 1e-9)
	require.InDelta(t, 0.0, resp.Summary.RawCostUsd, 1e-9, "空区间 raw_cost_usd 恒 0（COALESCE 路径）")
	require.Empty(t, resp.Trend)
}

func TestPGOverviewCacheHit(t *testing.T) {
	now := time.Now().UTC()
	day0 := now.Truncate(24 * time.Hour)
	repos := overviewPGTestDB(t, day0.Add(-24*time.Hour), day0.Add(24*time.Hour))
	overviewSeedBuckets(t, repos,
		overviewBucket(day0.Add(3*time.Hour), 7, 10, 1, 100, 50, 150, 0, 100_000),
	)
	cnt := &countingStore{Store: repos}
	until := day0.Add(2 * time.Second)
	snap := domain.NewInflightSnapshot(1, until, domain.InflightComplete, nil, map[int64]int64{1: 7}, nil)
	h, router := overviewPGRouter(t, cnt, stubSched{}, OpsOptions{Inflight: func(context.Context) domain.InflightSnapshot { return snap }})
	h.now = func() time.Time { return day0 }

	w := router("GET", "/api/admin/overview")
	require.Equal(t, http.StatusOK, w.Code)
	var first OverviewResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &first))
	aggs := cnt.statAggs.Load()
	require.Equal(t, int64(3), aggs, "首次调用 = summary+trend+resources 三次聚合")

	// 慢面按值缓存；实时数与状态只写响应副本，换代不刷新慢面的 TTL。
	require.EqualValues(t, 7, first.Accounts.Concurrency)
	require.Equal(t, 30*time.Second, h.overviewCache.ttl)
	require.Len(t, h.overviewCache.items, 1)
	cached := maps.Clone(h.overviewCache.items)
	for _, it := range cached {
		base := it.value.(OverviewResponse)
		require.Zero(t, base.Accounts.Concurrency)
		require.Empty(t, base.Accounts.InflightStatus)
	}
	snap = domain.NewInflightSnapshot(2, until, domain.InflightPartial, nil, map[int64]int64{1: 2}, nil)
	w = router("GET", "/api/admin/overview")
	var second OverviewResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &second))
	require.Equal(t, aggs, cnt.statAggs.Load(), "TTL 内二次调用零聚合")
	require.Equal(t, first.Summary.Requests, second.Summary.Requests)
	require.Equal(t, int64(2), second.Accounts.Concurrency, "30s 内也要看到换代后的在途数")
	require.Equal(t, "partial", string(second.Accounts.InflightStatus))
	snap = domain.NewInflightSnapshot(3, until, domain.InflightUnavailable, nil, nil, nil)
	w = router("GET", "/api/admin/overview")
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &second))
	require.Zero(t, second.Accounts.Concurrency)
	require.Equal(t, "unavailable", string(second.Accounts.InflightStatus))
	require.Equal(t, first.Summary, second.Summary)
	require.Equal(t, aggs, cnt.statAggs.Load())
	require.Equal(t, cached, h.overviewCache.items)

	// 不同参数 → 缓存键分离 → 重新聚合
	w = router("GET", "/api/admin/overview?days=2")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &second))
	require.Equal(t, aggs+3, cnt.statAggs.Load(), "days 参数入缓存键——重新聚合")
}

func TestPGOverviewCacheDayRollover(t *testing.T) {
	now := time.Now().UTC()
	day0 := now.Truncate(24 * time.Hour)
	repos := overviewPGTestDB(t, day0.Add(-24*time.Hour), day0.Add(48*time.Hour))
	overviewSeedBuckets(t, repos,
		overviewBucket(day0.Add(3*time.Hour), 7, 10, 1, 100, 50, 150, 0, 100_000),
	)
	cnt := &countingStore{Store: repos}
	h, router := overviewPGRouter(t, cnt, stubSched{}, OpsOptions{})

	// 时钟固定今日（23:59:59——午夜前最后时刻）：summary 含今日桶
	fakeNow := day0.Add(24*time.Hour - time.Second)
	h.now = func() time.Time { return fakeNow }
	w := router("GET", "/api/admin/overview")
	require.Equal(t, http.StatusOK, w.Code)
	var resp OverviewResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, int64(10), resp.Summary.Requests)
	aggs := cnt.statAggs.Load()

	// 跨 UTC 午夜滚转（时钟 +1 天 00:00:01）：缓存键含日界 → 未命中 → 重新
	// 聚合；summary"今日" = 新日界（无种子桶 → 0）
	fakeNow = day0.Add(24*time.Hour + time.Second)
	w = router("GET", "/api/admin/overview")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Greater(t, cnt.statAggs.Load(), aggs, "跨午夜键分离——重新聚合")
	require.Equal(t, int64(0), resp.Summary.Requests, "新日界今日无数据")
}

func TestPGUsersTopTopNOtherAndEmail(t *testing.T) {
	repos, _ := probePGBase(t)
	seedUsersPG(t, repos, 4)
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	// 两地第一名各 5，第二名同为用户 3；合并后 4+4 反超。99 不存在。
	snap := domain.NewInflightSnapshot(1, now.Add(2*time.Second), domain.InflightComplete, map[int64]int64{1: 5, 2: 5, 3: 4 + 4, 4: 2, 99: 1}, nil, nil)
	var queried []int64
	cnt := &countingStore{Store: repos, onEmail: func(ids []int64) { queried = ids }}
	h, router := overviewPGRouter(t, cnt, stubSched{}, OpsOptions{Inflight: func(context.Context) domain.InflightSnapshot { return snap }})
	h.now = func() time.Time { return now }

	// 缺省 top=20 → 全部在途（过滤 0），降序；other = 0
	w := router("GET", "/api/admin/users-top")
	require.Equal(t, http.StatusOK, w.Code)
	var resp UsersTopResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Users, 5)
	require.Equal(t, UsersTopEntry{UserId: 3, Email: "u3@x.test", Concurrency: 8}, resp.Users[0])
	require.Equal(t, UsersTopEntry{UserId: 1, Email: "u1@x.test", Concurrency: 5}, resp.Users[1])
	require.Equal(t, UsersTopEntry{UserId: 2, Email: "u2@x.test", Concurrency: 5}, resp.Users[2])
	require.Equal(t, int64(1), resp.Users[4].Concurrency)
	require.Equal(t, int64(99), resp.Users[4].UserId)
	require.Equal(t, "", resp.Users[4].Email, "缺失用户 email 空串兜底")
	require.Equal(t, int64(0), resp.OtherConcurrency)

	// top=2 → Top2 + other = 其余在途合计（5+2+1）
	w = router("GET", "/api/admin/users-top?top=2")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Users, 2)
	require.Equal(t, int64(8), resp.Users[0].Concurrency)
	require.Equal(t, int64(5), resp.Users[1].Concurrency)
	require.Equal(t, int64(8), resp.OtherConcurrency)
	require.Equal(t, []int64{3, 1}, queried, "只批量查榜内邮箱")
	require.EqualValues(t, 2, cnt.emailCalls.Load())

	// 换代后相同 top 也不能复用旧榜；用超过上限的数据验证钳制。
	users := make(map[int64]int64)
	for id := int64(1); id <= 101; id++ {
		users[id] = 1
	}
	snap = domain.NewInflightSnapshot(2, now.Add(2*time.Second), domain.InflightPartial, users, nil, nil)
	for _, tc := range []struct {
		query string
		n     int
	}{{"", 20}, {"?top=0", 20}, {"?top=500", 100}} {
		w = router("GET", "/api/admin/users-top"+tc.query)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, "partial", string(resp.InflightStatus))
		require.Len(t, resp.Users, tc.n)
		require.Len(t, queried, tc.n)
		require.EqualValues(t, 101-tc.n, resp.OtherConcurrency)
	}
	require.EqualValues(t, 4, cnt.emailCalls.Load())
	require.Len(t, h.usersTopCache.items, 3, "缓存仅按归一化 top 分槽，不累计历史代")
}

func TestPGUsersTopCacheHitAndEmpty(t *testing.T) {
	repos, _ := probePGBase(t)
	seedUsersPG(t, repos, 3)
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	until := now.Add(2 * time.Second)
	snap := domain.NewInflightSnapshot(1, until, domain.InflightComplete, map[int64]int64{1: 12, 2: 9, 3: 5}, nil, nil)
	cnt := &countingStore{Store: repos}
	h, router := overviewPGRouter(t, cnt, stubSched{}, OpsOptions{Inflight: func(context.Context) domain.InflightSnapshot { return snap }})
	h.now = func() time.Time { return now }

	w := router("GET", "/api/admin/users-top")
	require.Equal(t, http.StatusOK, w.Code)
	var resp UsersTopResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Users, 3)
	require.Equal(t, int64(1), cnt.emailCalls.Load(), "首次调用一次 IN 查询")

	// 同代命中，不查邮箱，不延长 TTL。
	require.Equal(t, "complete", string(resp.InflightStatus))
	cached := maps.Clone(h.usersTopCache.items)
	now = until.Add(-time.Nanosecond)
	w = router("GET", "/api/admin/users-top")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, int64(1), cnt.emailCalls.Load(), "TTL 内二次调用零查询")
	require.Len(t, resp.Users, 3)

	now = until // 取到快照后、响应前恰好过期，命中也不能返回旧榜或重查邮箱。
	w = router("GET", "/api/admin/users-top")
	require.JSONEq(t, `{"inflight_status":"unavailable","users":[],"other_concurrency":0}`, w.Body.String())
	require.Equal(t, cached, h.usersTopCache.items)
	snap = domain.NewInflightSnapshot(2, now.Add(2*time.Second), domain.InflightUnavailable, nil, nil, nil)
	w = router("GET", "/api/admin/users-top")
	require.JSONEq(t, `{"inflight_status":"unavailable","users":[],"other_concurrency":0}`, w.Body.String())
	snap = domain.NewInflightSnapshot(3, now.Add(2*time.Second), domain.InflightComplete, nil, nil, nil)
	w = router("GET", "/api/admin/users-top")
	require.JSONEq(t, `{"inflight_status":"complete","users":[],"other_concurrency":0}`, w.Body.String())
	require.EqualValues(t, 1, cnt.emailCalls.Load(), "空榜不查邮箱")
}

func TestPGUsersTopSlowGeneration(t *testing.T) {
	repos, _ := probePGBase(t)
	seedUsersPG(t, repos, 2)
	started := make(chan struct{})
	barrier, resume := context.WithTimeout(t.Context(), 5*time.Second)
	defer resume()
	cnt := &countingStore{Store: repos, onEmail: func(ids []int64) {
		if len(ids) == 1 && ids[0] == 1 {
			close(started)
			<-barrier.Done()
		}
	}}
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	snap := domain.NewInflightSnapshot(1, now.Add(2*time.Second), domain.InflightComplete, map[int64]int64{1: 4, 2: 3}, nil, nil)
	reads := 0
	h, get := overviewPGRouter(t, cnt, stubSched{}, OpsOptions{Inflight: func(context.Context) domain.InflightSnapshot {
		reads++
		return snap
	}})
	h.now = func() time.Time { return now }
	const path = "/api/admin/users-top?top=1"
	old := make(chan *httptest.ResponseRecorder, 1)
	go func() { old <- get("GET", path) }()
	select {
	case <-started:
	case <-barrier.Done():
		t.Fatal("old generation did not reach email lookup")
	}
	now = now.Add(9 * time.Second) // 旧请求仍在等邮箱，已超过 6s 报告 TTL + 2s 共享窗口。
	snap = domain.NewInflightSnapshot(2, now.Add(2*time.Second), domain.InflightPartial, map[int64]int64{2: 7}, nil, nil)
	current := get("GET", path)
	require.NoError(t, barrier.Err(), "新代不等待旧代查询")
	resume()
	late := <-old
	require.Equal(t, http.StatusOK, late.Code)
	require.JSONEq(t, `{"inflight_status":"unavailable","users":[],"other_concurrency":0}`, late.Body.String())
	require.Equal(t, http.StatusOK, current.Code)
	require.Contains(t, current.Body.String(), `"user_id":2`)
	require.JSONEq(t, current.Body.String(), get("GET", path).Body.String(), "旧代慢查询不能冒用新代")
	require.EqualValues(t, 2, cnt.emailCalls.Load(), "旧代不能挤掉同代缓存")

	// 新一轮读数到达时仅剩 500ms，即便没有其他请求换代，邮箱返回时也不能重新起算 TTL。
	cached := maps.Clone(h.usersTopCache.items)
	now = now.Add(2 * time.Second)
	snap = domain.NewInflightSnapshot(3, now.Add(2*time.Second), domain.InflightPartial, map[int64]int64{1: 5, 2: 4}, nil, nil)
	now = now.Add(1500 * time.Millisecond)
	cnt.onEmail = func([]int64) { now = now.Add(500 * time.Millisecond) }
	require.JSONEq(t, `{"inflight_status":"unavailable","users":[],"other_concurrency":0}`, get("GET", path).Body.String())
	require.Equal(t, cached, h.usersTopCache.items, "过期响应不落缓存")
	require.Equal(t, 4, reads, "不额外读聚合")
	require.EqualValues(t, 3, cnt.emailCalls.Load(), "不补查邮箱")

	// 邮箱查询本身失败时，观测过期不能把原有服务错误吞成 200。
	snap = domain.NewInflightSnapshot(4, now.Add(2*time.Second), domain.InflightComplete, map[int64]int64{1: 1}, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cnt.onEmail = func([]int64) { now = now.Add(2 * time.Second); cancel() }
	w := httptest.NewRecorder()
	h.GetAdminUsersTop(w, httptest.NewRequestWithContext(ctx, "GET", path, nil), GetAdminUsersTopParams{Top: new(1)})
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Equal(t, cached, h.usersTopCache.items)
}

// TestPGOverviewTrendUTCDayBoundary 非 UTC 会话日界回归：trend
// 日桶必须按统计时区日界分组（未配置 = UTC；与 summary 的 Go 侧统计时区区间
// 一致）。bug 形态：date_trunc('day', timestamptz) 按会话 TimeZone 截断——
// America/New_York（UTC-4/5）会话下 UTC 00:30 的桶会落入前一日桶（date 标签
// 偏移一天）。本用例用默认 UTC 装配 + 独立 NY 会话池跑真实趋势 SQL；先断言
// 会话 TZ 生效（防 options 参数静默失效 → 测试真空退化）。配置时区驱动分组的
// 正向断言在 repository/pg_stat_zone_test.go。
func TestPGOverviewTrendUTCDayBoundary(t *testing.T) {
	now := time.Now().UTC()
	day0 := now.Truncate(24 * time.Hour)
	repos := overviewPGTestDB(t, day0.Add(-24*time.Hour), day0.Add(24*time.Hour))
	ctx := context.Background()
	overviewSeedBuckets(t, repos,
		overviewBucket(day0.Add(-30*time.Minute), 7, 3, 0, 30, 15, 45, 0, 30_000), // UTC 前一日 23:30
		overviewBucket(day0.Add(30*time.Minute), 7, 5, 1, 50, 25, 75, 0, 50_000),  // UTC 今日 00:30
	)

	dsn := pgtest.Clone(t)
	if strings.Contains(dsn, "?") {
		dsn += "&options=-c%20TimeZone%3DAmerica%2FNew_York"
	} else {
		dsn += "?options=-c%20TimeZone%3DAmerica%2FNew_York"
	}
	nyPool := pgtest.OpenPool(t, dsn)
	conn, err := nyPool.Acquire(ctx)
	require.NoError(t, err)
	var tz string
	require.NoError(t, conn.QueryRow(ctx, `SHOW TimeZone`).Scan(&tz))
	require.Equal(t, "America/New_York", tz, "会话 TZ 必须生效（否则本测试真空）")
	conn.Release()
	nyDB := stdlib.OpenDBFromPool(nyPool)
	t.Cleanup(func() { _ = nyDB.Close() })
	nyRepos, err := repository.NewWithPG(t.Context(), entsql.OpenDB(dialect.Postgres, nyDB), false, nyPool)
	require.NoError(t, err)

	tr, err := nyRepos.Stats.ScanStatsDaysCube(ctx, day0.Add(-24*time.Hour), day0.Add(24*time.Hour), 0, time.UTC)
	require.NoError(t, err)
	// 修复前：NY 会话下 UTC 00:30 桶落前一日 → 1 桶且日期错位；修复后 2 桶按 UTC 日界
	// （请求缺省 timezone = UTC——绑定参数支配，会话 TimeZone 不泄漏）。
	require.Len(t, tr, 2, "NY 会话下仍按 UTC 日界分桶")
	require.Equal(t, day0.Add(-24*time.Hour).Format("2006-01-02"), tr[0].Date.Format("2006-01-02"))
	require.Equal(t, int64(3), tr[0].Requests)
	require.Equal(t, day0.Format("2006-01-02"), tr[1].Date.Format("2006-01-02"))
	require.Equal(t, int64(5), tr[1].Requests)
}

// pgUserStatus 真实 PG 用户快照 provider（RequireJWT 快照校验；fail-closed）。
type pgUserStatus struct{ repos *repository.Repository }

func (p pgUserStatus) UserSnapshot(userID int64) (domain.UserSnapshot, bool) {
	u, err := p.repos.Users.GetUser(context.Background(), userID)
	if err != nil {
		return domain.UserSnapshot{}, false
	}
	return domain.UserSnapshot{Status: u.Status, Role: u.Role}, true
}

// AuthenticateManagement 补全 auth.SnapshotProvider（users-only → mgmt 恒 false）。
func (p pgUserStatus) AuthenticateManagement(*http.Request) (domain.ManagementKeyMeta, bool) {
	return domain.ManagementKeyMeta{}, false
}

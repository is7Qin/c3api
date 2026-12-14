// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// org-admin-completeness A9 的**真库**证据：回填工具把 `usage_logs` 的已落库明细
// 聚合进三张桶，且**不改水位**、重跑幂等、与 stats-agg 互斥、干跑不写库。
//
// 每个用例一份克隆私有库（pgtest 的既有语义），因此可以断言「分区是工具自己建的」：
// 桶表的历史日分区在克隆库里并不存在（bootstrap 只建当日+次日）。

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	"github.com/is7qin/c3api/pkg/logx"

	// 注册 pgtest 的迁移模板钩子（模板库 = 迁移后的完整 schema）。
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// backfillFixture 一份回填夹具：克隆库 + 真仓储 + 固定种子的 usage_logs 行。
type backfillFixture struct {
	dsn   string
	pool  *pgxpool.Pool
	repos *repository.Repository
	log   *logx.Logger
	plan  backfillPlan
	orgID int64
	// seedHour 是种子行的整点（UTC），落在 plan 覆盖的窗口内。
	seedHour time.Time
}

// newBackfillFixture 建库 + 造一条真实组织与一条真实分组（桶表的两个外键），
// 再把组织付款行播进 `usage_logs` 的**历史日分区**（回填的输入面）。
func newBackfillFixture(t *testing.T) *backfillFixture {
	t.Helper()
	ctx := context.Background()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	t.Cleanup(pool.Close)
	repos, err := openRepository(ctx, pool)
	require.NoError(t, err)

	logPath := filepath.Join(t.TempDir(), "backfill.log")
	log, err := logx.New("info", logPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })

	owner, err := repos.CreateUser(ctx, &domain.User{
		Email: "backfill-owner@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	member, err := repos.CreateUser(ctx, &domain.User{
		Email: "backfill-member@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	group, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "backfill-g1", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	org, err := repos.CreateOrganization(ctx, "backfill-org", owner.ID)
	require.NoError(t, err)

	// 种子窗口：3 天前的 10:00 UTC（历史日分区不存在 ⇒ 由本用例显式建 usage_logs
	// 那一日；三张桶表的分区**故意不建**——它们必须由工具自己预建）。
	now := time.Now().UTC()
	seedHour := now.Truncate(24 * time.Hour).AddDate(0, 0, -3).Add(10 * time.Hour)
	require.NoError(t, repos.Partitions.EnsureUsageLogPartitions(ctx, seedHour, seedHour))

	kindOrg := domain.PayerKindOrg
	payerID := org.ID
	mk := func(rid string, at time.Time, cost int64, payer *int64) *domain.UsageLog {
		l := &domain.UsageLog{
			RequestID: rid, UserID: member.ID, Model: "gpt-4o", Format: domain.FormatOpenAIChat,
			ErrorType: domain.ErrNone, Cost: cost, InputTokens: 10, OutputTokens: 1, TotalTokens: 11,
			GroupID: group.ID, CreatedAt: at,
		}
		if payer != nil {
			l.PayerKind, l.PayerID = &kindOrg, payer
		}
		return l
	}
	require.NoError(t, repos.Usages.InsertBatch(ctx, []*domain.UsageLog{
		// 组织付款两行（同一小时、同模型、同组）⇒ 一个 cube 桶 + 一个组织小时桶。
		mk("backfill-org-1", seedHour.Add(10*time.Minute), 100, &payerID),
		mk("backfill-org-2", seedHour.Add(20*time.Minute), 200, &payerID),
		// 个人付款一行（payer NULL）⇒ 只进 cube/entity，**不进**组织桶。
		mk("backfill-personal-1", seedHour.Add(30*time.Minute), 999, nil),
	}))

	// 计划区间：种子小时前 1h 到后 2h（3 个窗口），覆盖种子行。
	plan := backfillPlan{
		From:  seedHour.Add(-time.Hour),
		To:    seedHour.Add(2 * time.Hour),
		Days:  1,
		Start: now,
	}
	return &backfillFixture{dsn: dsn, pool: pool, repos: repos, log: log, plan: plan, orgID: org.ID, seedHour: seedHour}
}

// countBuckets 三张桶表在计划区间内的行数（断言「只有工具能写出来的东西」）。
func (f *backfillFixture) countBuckets(t *testing.T) (cube, entity, orgGroup int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.pool.QueryRow(ctx,
		`SELECT (SELECT COUNT(*) FROM usage_stats WHERE bucket_time >= $1 AND bucket_time < $2),
		        (SELECT COUNT(*) FROM usage_entity_stats WHERE bucket_time >= $1 AND bucket_time < $2),
		        (SELECT COUNT(*) FROM usage_org_group_hourly WHERE bucket_time >= $1 AND bucket_time < $2)`,
		f.plan.From, f.plan.To).Scan(&cube, &entity, &orgGroup))
	return cube, entity, orgGroup
}

// bucketPartitionNames 三张桶表当前存在的分区名（升序）。
//
// 分区名 = {table}_{YYYYMMDD}（UTC 日；命名规则的唯一事实源在 repository 的
// tablePartitionName）。只读 pg_class（便宜、无副作用），用于断言「工具没建分区」。
func (f *backfillFixture) bucketPartitionNames(t *testing.T) []string {
	t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT relname FROM pg_class
		  WHERE relkind = 'r'
		    AND relname ~ '^(usage_stats|usage_entity_stats|usage_org_group_hourly)_[0-9]{8}$'
		  ORDER BY relname`)
	require.NoError(t, err)
	defer rows.Close()
	names := make([]string, 0, 8)
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}

// orgGroupCost 本组织在组织小时桶里的成本合计（报表读的就是这一张）。
func (f *backfillFixture) orgGroupCost(t *testing.T) int64 {
	t.Helper()
	var cost int64
	require.NoError(t, f.pool.QueryRow(context.Background(),
		`SELECT COALESCE(SUM(cost), 0)::bigint FROM usage_org_group_hourly
		  WHERE org_id = $1 AND bucket_time >= $2 AND bucket_time < $3`,
		f.orgID, f.plan.From, f.plan.To).Scan(&cost))
	return cost
}

// TestBackfillWritesBucketsKeepsWatermarkRevivesOnRerun A9 主用例：
//
//	① 干跑不写库（桶表仍为空、水位行仍未创建）；
//	② 真跑：分区预建成功 ⇒ 三张桶表都有行，组织小时桶只含**组织付款**（999 不在内）；
//	③ 零水位 ⇒ 初始化为 Start − lag（不是 epoch、不是 windowEnd）；
//	④ 重跑幂等（行数与金额不变，水位仍不变）。
func TestBackfillWritesBucketsKeepsWatermarkRevivesOnRerun(t *testing.T) {
	f := newBackfillFixture(t)
	ctx := context.Background()

	// —— ① 干跑不写库 ——
	// 干跑走真实的 dryRunReport（它只调 estimateUsageRows：pg_class 只读查询），
	// 然后断言两边都没动：桶表零行、水位行不存在。
	cfg := &config.Config{
		DB:    config.DBConfig{DSN: f.dsn, MaxConns: 4},
		Usage: config.UsageConfig{LogRetentionDays: 30, StatsRetentionDays: 180},
	}
	require.NoError(t, dryRunReport(cfg, f.log, f.plan), "干跑必须成功（只读）")
	cube, entity, orgGroup := f.countBuckets(t)
	require.Zero(t, cube, "干跑后 usage_stats 必须仍为空")
	require.Zero(t, entity, "干跑后 usage_entity_stats 必须仍为空")
	require.Zero(t, orgGroup, "干跑后 usage_org_group_hourly 必须仍为空")
	wmBefore, err := f.repos.Stats.LoadStatsAggWatermark(ctx)
	require.NoError(t, err)
	require.True(t, wmBefore.IsZero(), "全新库不得有水位行（工具负责初始化）")

	// —— ②/③ 真跑 ——
	require.Equal(t, 0, runBackfill(ctx, f.repos, f.plan, f.log), "回填必须成功")

	cube, entity, orgGroup = f.countBuckets(t)
	require.Positive(t, cube, "usage_stats 必须有行（cube 桶）")
	require.Positive(t, entity, "usage_entity_stats 必须有行（实体桶）")
	require.Equal(t, int64(1), orgGroup, "usage_org_group_hourly 恰一行（同组织×同组×同小时合并）")
	require.Equal(t, int64(300), f.orgGroupCost(t),
		"组织小时桶只含**组织付款**两行（100+200）；个人付款 999 不得进组织桶")

	// 组织桶的请求数同样只有 org 的两行（谓词 = payer_kind='org' AND payer_id IS NOT NULL）。
	var reqs, errs int64
	require.NoError(t, f.pool.QueryRow(ctx,
		`SELECT SUM(request_count)::bigint, SUM(error_count)::bigint FROM usage_org_group_hourly
		  WHERE org_id = $1 AND bucket_time >= $2 AND bucket_time < $3`,
		f.orgID, f.plan.From, f.plan.To).Scan(&reqs, &errs))
	require.Equal(t, int64(2), reqs)
	require.Zero(t, errs)

	// 零水位初始化 = Start − lag（不是 epoch，也不是任何窗口边界）。
	wmAfter, err := f.repos.Stats.LoadStatsAggWatermark(ctx)
	require.NoError(t, err)
	require.False(t, wmAfter.IsZero(), "回填后水位必须非零（zero 会被 worker 解释成「扫全史」）")
	require.WithinDuration(t, f.plan.Start.Add(-backfillWatermarkLag), wmAfter, time.Second,
		"水位初始化 = now − lag（根 AGENTS 数据不变量 6）")

	// —— ④ 重跑幂等：行数与金额不变，水位不变 ——
	cubeBefore, entityBefore, orgGroupBefore := f.countBuckets(t)
	require.Equal(t, 0, runBackfill(ctx, f.repos, f.plan, f.log), "重跑必须成功（覆盖语义）")
	cube2, entity2, orgGroup2 := f.countBuckets(t)
	require.Equal(t, cubeBefore, cube2, "重跑不得让 cube 桶翻倍")
	require.Equal(t, entityBefore, entity2, "重跑不得让实体桶翻倍")
	require.Equal(t, orgGroupBefore, orgGroup2, "重跑不得让组织小时桶翻倍（ON CONFLICT DO UPDATE 覆盖）")
	require.Equal(t, int64(300), f.orgGroupCost(t), "重跑后金额不变（覆盖不是累加）")
	wmAfter2, err := f.repos.Stats.LoadStatsAggWatermark(ctx)
	require.NoError(t, err)
	require.WithinDuration(t, wmAfter, wmAfter2, time.Millisecond, "回填**不推进水位**（wmTo = 读到的值）")
}

// TestBackfillRefusesWhenStatsAggLockHeld A9 的互斥面：工具持有的必须是 worker 的
// **同一把** advisory lock。别人持锁时工具不写任何窗口并返回非零退出码，且
// **连分区都不建**——抢锁必须是所有写（包括 `Ensure*Partitions` 的 DDL）之前的第一步
// （P6 修正：原先「先预建分区 → 再抢锁」会让拿不到锁时分区已落地）。
func TestBackfillRefusesWhenStatsAggLockHeld(t *testing.T) {
	f := newBackfillFixture(t)
	ctx := context.Background()

	// 分区基线：克隆库带着模板的当日+次日分区；计划窗口覆盖的是 3 天前的历史日，
	// 其分区必须**不存在**（否则下面的断言证明不了工具没建分区）。
	partitionsBefore := f.bucketPartitionNames(t)
	seedDay := f.seedHour.UTC().Truncate(24 * time.Hour)
	for _, table := range []string{"usage_stats", "usage_entity_stats", "usage_org_group_hourly"} {
		name := fmt.Sprintf("%s_%s", table, seedDay.UTC().Format("20060102"))
		require.NotContains(t, partitionsBefore, name,
			"夹具前提：桶表分区 %s 不得预存在（否则无法证明拿不到锁时工具没建分区）", name)
	}

	// 用仓储的既有导出面抢锁（与 stats-agg worker 完全同一条路径）。
	release, ok, err := f.repos.Stats.AcquireStatsAggLock(ctx)
	require.NoError(t, err)
	require.True(t, ok, "夹具自身必须能拿到锁（否则本用例证明不了任何事）")
	defer release()

	require.Equal(t, exitStatsAggBusy, runBackfill(ctx, f.repos, f.plan, f.log),
		"聚合锁被占用时必须退出（exitStatsAggBusy），不许「等一等再试」")
	cube, entity, orgGroup := f.countBuckets(t)
	require.Zero(t, cube+entity+orgGroup, "拿不到锁 ⇒ 零窗口被写")
	wm, err := f.repos.Stats.LoadStatsAggWatermark(ctx)
	require.NoError(t, err)
	require.True(t, wm.IsZero(), "拿不到锁 ⇒ 连水位都不许初始化")
	require.Equal(t, partitionsBefore, f.bucketPartitionNames(t),
		"拿不到锁 ⇒ 连分区都不许预建（抢锁必须先于 Ensure*Partitions 的 DDL）")
}

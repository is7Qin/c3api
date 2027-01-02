// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/db/migrate"
	"github.com/is7qin/c3api/internal/db/migrate/catalog"
	"github.com/is7qin/c3api/internal/discovery"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	"github.com/is7qin/c3api/pkg/redisx"
)

// 0016 停机闸门（spec money-unit-scale §4 S2.4）的 CLI 层证据（验收 A7）：
//
//   - Redis discovery 里还有活实例 + 没传 `-allow-live-members` ⇒ **非 0 退出**，且
//     账本里没有 0016 的一行（拒绝发生在任何写入之前，与 contract 闸门同位置）；
//   - 显式 `-allow-live-members` ⇒ 应用；
//   - 只有**过期**心跳（score 早于 memberTTL）⇒ 不拦（那正是「缩到 0 并等 20s」之后
//     的状态，闸门不能把正常停机发布挡在门外）；
//   - `-target` 没走到 0016 ⇒ 不连 Redis、不拦（运维可能这次只升到 15）。
//
// 为什么这条用例必须走 runMigrate（= 真的命令行路径）而不是只测 preflight 函数：
// 「退出码」与「一行都没写」是运维唯一能看到的两件事；只测内部函数会把 flag 解析、
// 闸门位置、账本副作用三处断开的地方全部漏掉。
func TestMigrateUpRefusesLiveMembersPG(t *testing.T) {
	ctx := context.Background()

	// 模板库是 head 形状（29）：先把 0029（人工订单凭证）、0028（账号重新接入）、0027（收银台截止时间）、0026（流式观测）、0025（账号出口）、0024（契约步）、
	// 0023（订阅四表 + orders 四列）、0022（钱包部分索引）与组织面五条
	// expand（0021…0017）回滚掉，再回滚 0016，得到「0016 还没应用」的现场（数据为空，
	// 单位往返的正确性由 internal/db/migrate 的 money_unit_scale_pg_test 证明）。
	newLegacyHeadDB := func(t *testing.T) (*sql.DB, string) {
		t.Helper()
		dsn := pgtest.Clone(t)
		db, err := sql.Open("pgx", dsn)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		for _, want := range []int64{29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17} {
			rolled, err := migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
			require.NoErrorf(t, err, "%04d 的 down 与本用例无关，必须先成功", want)
			require.Len(t, rolled.Rolled, 1)
			require.Equal(t, want, rolled.Rolled[0].Version, "按版本倒序回滚到 0015")
		}
		rolled, err := migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
		require.NoError(t, err)
		require.Len(t, rolled.Rolled, 1)
		require.Equal(t, int64(16), rolled.Rolled[0].Version, "现场必须是「0016 待应用」")
		return db, dsn
	}

	t.Run("live member without the flag is refused before any write", func(t *testing.T) {
		db, dsn := newLegacyHeadDB(t)
		mr, client := newPreflightRedis(t)
		require.NoError(t, client.ZAdd(ctx, discovery.MembersKey, redis.Z{
			Score:  float64(time.Now().UnixMilli()),
			Member: "old-pod-1",
		}).Err())

		cfg := &config.Config{
			DB:    config.DBConfig{DSN: dsn, MaxConns: 4},
			Redis: config.RedisConfig{Addr: mr.Addr()},
		}
		require.NotZero(t, runMigrate(cfg, migrateOptions{Command: migrateCmdUp}),
			"有活跃实例时 -migrate up 必须非 0 退出")
		require.False(t, ledgerHasVersion(t, db, 16),
			"拒绝必须发生在任何写入之前：账本里不得留下 0016 的行")
	})

	t.Run("allow-live-members applies the migration", func(t *testing.T) {
		db, dsn := newLegacyHeadDB(t)
		mr, client := newPreflightRedis(t)
		require.NoError(t, client.ZAdd(ctx, discovery.MembersKey, redis.Z{
			Score:  float64(time.Now().UnixMilli()),
			Member: "old-pod-1",
		}).Err())

		cfg := &config.Config{
			DB:    config.DBConfig{DSN: dsn, MaxConns: 4},
			Redis: config.RedisConfig{Addr: mr.Addr()},
		}
		// 除 `-allow-live-members` 外还要 `-allow-contract`：从 15 升到 head 会跨过
		// 0024 这条 contract（本用例不是 contract 闸门的判据，那条在
		// TestMigrateUpBootstrapsEmptyDatabasePG 与 migrate 包里）。`-target` 不能只
		// 升到 16——分区引导要求所有登记的分区父表都在（0021 建的那张正是被回滚掉的）。
		require.Zero(t, runMigrate(cfg, migrateOptions{
			Command: migrateCmdUp, AllowLiveMembers: true, AllowContract: true,
		}), "-allow-live-members 是显式承认，闸门必须放行")
		require.True(t, ledgerHasVersion(t, db, 16), "放行后 0016 必须真的应用")
		require.True(t, ledgerHasVersion(t, db, 24), "0024 也落地")
		require.True(t, ledgerHasVersion(t, db, 25), "0025 也落地")
		require.True(t, ledgerHasVersion(t, db, 26), "0026 也落地")
		require.True(t, ledgerHasVersion(t, db, 27), "0027 也落地")
		require.True(t, ledgerHasVersion(t, db, 28), "0028 也落地")
		require.True(t, ledgerHasVersion(t, db, 29), "一路升到 head（0029 也落地）")
	})

	t.Run("expired heartbeat does not block", func(t *testing.T) {
		db, dsn := newLegacyHeadDB(t)
		mr, client := newPreflightRedis(t)
		// 20s 前的 score：比 memberTTL(15s) 早 ⇒ 下一个心跳 tick 就会把它剪掉，
		// 等价于「replicas=0 且已等过 keyTTL」。
		require.NoError(t, client.ZAdd(ctx, discovery.MembersKey, redis.Z{
			Score:  float64(time.Now().Add(-20 * time.Second).UnixMilli()),
			Member: "dead-pod-1",
		}).Err())
		cfg := &config.Config{
			DB:    config.DBConfig{DSN: dsn, MaxConns: 4},
			Redis: config.RedisConfig{Addr: mr.Addr()},
		}
		require.NoError(t, exclusiveUpPreflight(ctx, cfg, db, migrateOptions{Command: migrateCmdUp}),
			"过期心跳不得阻塞升级（停机发布正是靠它放行）")
	})

	t.Run("target below the migration skips the check", func(t *testing.T) {
		db, dsn := newLegacyHeadDB(t)
		// Redis 指向一个**不存在**的地址：只要 preflight 连了 Redis 就会失败。
		cfg := &config.Config{
			DB:    config.DBConfig{DSN: dsn, MaxConns: 4},
			Redis: config.RedisConfig{Addr: "127.0.0.1:1"},
		}
		require.NoError(t, exclusiveUpPreflight(ctx, cfg, db, migrateOptions{Command: migrateCmdUp, Target: 15}),
			"-target 15 不会应用 0016 ⇒ 连 Redis 都不该连（不变式破例被压到最小）")
	})

	t.Run("unreachable redis fails closed", func(t *testing.T) {
		db, dsn := newLegacyHeadDB(t)
		cfg := &config.Config{
			DB:    config.DBConfig{DSN: dsn, MaxConns: 4},
			Redis: config.RedisConfig{Addr: "127.0.0.1:1"},
		}
		err := exclusiveUpPreflight(ctx, cfg, db, migrateOptions{Command: migrateCmdUp})
		require.Error(t, err, "拿不到在线实例清单时必须 fail-closed，而不是赌没人写库")
		require.Contains(t, err.Error(), "-allow-live-members", "错误文案必须指名唯一的逃生口")
	})
}

func TestAccountEgressMigrationPreflightPG(t *testing.T) {
	testAccountMigrationPreflight(t, 25)
}

func TestAccountReentryMigrationPreflightPG(t *testing.T) {
	require.Equal(t, []int64{16, 25, 28}, migrate.NeedsZeroInstances())
	testAccountMigrationPreflight(t, 28)
}

// 各测一步，避免其它停机迁移遮蔽漏检。
func testAccountMigrationPreflight(t *testing.T, version int64) {
	t.Helper()
	ctx := t.Context()
	db, dsn := openProbeDBWithDSN(t)
	_, err := migrate.Up(ctx, db, migrate.UpOptions{Target: version - 1, AllowContract: true})
	require.NoError(t, err)
	mr, client := newPreflightRedis(t)
	// discovery 只取活跃下界；固定远期 score 让这条心跳不会在用例中途失效。
	require.NoError(t, client.ZAdd(ctx, discovery.MembersKey, redis.Z{Score: 1 << 52, Member: "old-pod"}).Err())
	cfg := &config.Config{
		DB:    config.DBConfig{DSN: dsn, MaxConns: 4},
		Redis: config.RedisConfig{Addr: mr.Addr()},
	}
	require.NoError(t, exclusiveUpPreflight(ctx, cfg, db, migrateOptions{Command: migrateCmdUp, Target: version - 1}))
	opt := migrateOptions{Command: migrateCmdUp, Target: version}
	require.NotZero(t, runMigrate(cfg, opt))
	require.False(t, ledgerHasVersion(t, db, version), "有旧实例时不得应用 %04d", version)
	require.NoError(t, client.ZRem(ctx, discovery.MembersKey, "old-pod").Err())
	_, err = db.ExecContext(ctx, `INSERT INTO public.settings (key, type, value, updated_at)
		VALUES ('default_user_balance', 'number', 'invalid', '2026-08-01')`)
	require.NoError(t, err)
	out := captureStdout(t, func() {
		require.Zero(t, runMigrate(cfg, opt))
	})
	require.NotContains(t, out, "default_user_balance", "只有 0016 待应用时才检查金额设置")
	require.NotContains(t, out, "money-unit")
	require.True(t, ledgerHasVersion(t, db, version))
}

// TestPreflightFlagGates 钉住新 flag 的闸门位置：只有 up 认 `-allow-live-members`。
func TestPreflightFlagGates(t *testing.T) {
	_, err := (&migrateFlags{allowLiveMembers: true}).options()
	require.ErrorContains(t, err, "-allow-live-members requires -migrate",
		"serve 路径不许带停机闸门的逃生口（启动期放行是 spec 明令禁止的替代方案）")

	opt, err := (&migrateFlags{command: migrateCmdUp, allowLiveMembers: true}).options()
	require.NoError(t, err)
	require.True(t, opt.AllowLiveMembers)

	// 其余子命令一律拒绝它（各自只带自己合法的伴生 flag：交叉 flag 的错误文案先命中，
	// 那样测的就不是本条闸门了）。
	for _, tc := range []struct {
		cmd   string
		flags *migrateFlags
	}{
		{migrateCmdDown, &migrateFlags{command: migrateCmdDown, allowDestructive: true}},
		{migrateCmdStatus, &migrateFlags{command: migrateCmdStatus}},
		{migrateCmdVerify, &migrateFlags{command: migrateCmdVerify}},
		{migrateCmdAdopt, &migrateFlags{command: migrateCmdAdopt}},
	} {
		flags := tc.flags
		flags.allowLiveMembers = true
		_, err := flags.options()
		require.ErrorContains(t, err, "-allow-live-members is not valid with -migrate "+tc.cmd,
			"只有 up 认这个 flag")
	}
}

// TestIsIntegerString 是 0016 SQL 侧 `value ~ '^-?[0-9]+$'` 的 Go 同款判据（提示用）。
// 两处不一致会让「迁移缩放了但没人提示」或反过来——所以逐个字面量与 SQL 对齐。
func TestIsIntegerString(t *testing.T) {
	for _, ok := range []string{"0", "1", "500000", "-3", "10000000000000000000"} {
		require.True(t, isIntegerString(ok), "%q 是整数串", ok)
	}
	for _, bad := range []string{"", "-", "1.5", " 1", "1 ", "1e5", "0x10", "+1", "abc"} {
		require.False(t, isIntegerString(bad), "%q 不是整数串", bad)
	}
}

// TestReportUnscalableSettingsPG 钉住提示的触发条件：只有「非整数串」的金额默认值才
// 警告；正常整数串不刷屏（迁移会缩放它，警告反而是噪声）。
func TestReportUnscalableSettingsPG(t *testing.T) {
	ctx := context.Background()
	dsn := pgtest.Clone(t)
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx,
		`INSERT INTO public.settings (key, type, value, updated_at) VALUES
		   ('default_user_balance', 'number', '500000', now()),
		   ('default_user_temp_balance', 'number', 'oops', now())
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	require.NoError(t, err)

	// 提示走 stdout（CLI 惯例），这里只断言不 panic/不返回错误：判据本身由
	// TestIsIntegerString 钉住，SQL 选择集由 0016 的 WHERE 子句钉住。
	reportUnscalableSettings(ctx, db)
}

// newPreflightRedis 起一个 miniredis 并返回它的客户端（经 redisx 这个全仓唯一构造点）。
func newPreflightRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(client) })
	return mr, client
}

// ledgerHasVersion 问「账本里有没有这一版」——闸门拒绝的唯一可信信号。
func ledgerHasVersion(t *testing.T, db *sql.DB, version int64) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM public.`+catalog.ControlTable+` WHERE version = $1)`, version).Scan(&exists))
	return exists
}

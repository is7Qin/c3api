// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"context"
	"database/sql"
	"testing"
	"testing/fstest"
	"time"

	// 注册 database/sql 的 pgx 驱动（探针库句柄走 database/sql）。
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/db/migrate"
	"github.com/is7qin/c3api/internal/db/migrate/catalog"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// `-migrate` 子命令的证据（自证 T5/T7 + 锁预算）：
//
//   - flag 闸门默认全拒（不连库，纯逻辑）；
//   - 空库跑完 up：35 张业务表 + 账本 + 当日/明日分区齐备，且再跑一次幂等；
//   - 撞 contract 且没有 -allow-contract ⇒ 整体拒绝，一行都没应用；
//   - 另一个会话持 ACCESS EXCLUSIVE 时 up 在 lock_timeout（3s）内失败退出。

// TestMigrateFlagGates 钉住子命令的参数闸门：破坏性动作必须显式、交叉 flag 必须
// 报错（悄悄忽略的 flag 等于"看起来生效了"的假象）。
func TestMigrateFlagGates(t *testing.T) {
	t.Run("serve path keeps every migrate flag off", func(t *testing.T) {
		_, err := (&migrateFlags{allowContract: true}).options()
		require.ErrorContains(t, err, "-allow-contract requires -migrate")
		_, err = (&migrateFlags{target: 3}).options()
		require.ErrorContains(t, err, "-target requires -migrate")
		_, err = (&migrateFlags{snapshot: "0001"}).options()
		require.ErrorContains(t, err, "-snapshot requires -migrate")

		opt, err := (&migrateFlags{}).options()
		require.NoError(t, err)
		require.Empty(t, opt.Command, "不带 -migrate 就是 serve")
	})

	t.Run("up maps allow-contract and target", func(t *testing.T) {
		opt, err := (&migrateFlags{command: "up", allowContract: true, target: 2}).options()
		require.NoError(t, err)
		require.Equal(t, "up", opt.Command)
		require.True(t, opt.AllowContract)
		require.Equal(t, int64(2), opt.Target)
	})

	t.Run("up rejects negative target", func(t *testing.T) {
		_, err := (&migrateFlags{command: "up", target: -1}).options()
		require.ErrorContains(t, err, "-target must be >= 0")
	})

	t.Run("down requires allow-destructive", func(t *testing.T) {
		_, err := (&migrateFlags{command: "down"}).options()
		require.ErrorContains(t, err, "-allow-destructive")

		opt, err := (&migrateFlags{command: "down", allowDestructive: true}).options()
		require.NoError(t, err)
		require.True(t, opt.AllowDestructive)
	})

	t.Run("adopt requires snapshot", func(t *testing.T) {
		_, err := (&migrateFlags{command: "adopt"}).options()
		require.ErrorContains(t, err, "-snapshot")

		opt, err := (&migrateFlags{command: "adopt", snapshot: "0001"}).options()
		require.NoError(t, err)
		require.Equal(t, "0001", opt.Snapshot)
	})

	t.Run("cross flags are rejected", func(t *testing.T) {
		_, err := (&migrateFlags{command: "adopt", allowContract: true, snapshot: "0001"}).options()
		require.ErrorContains(t, err, "-allow-contract is not valid with -migrate adopt")
		_, err = (&migrateFlags{command: "status", target: 1}).options()
		require.ErrorContains(t, err, "-target is not valid with -migrate status")
		_, err = (&migrateFlags{command: "up", snapshot: "0001"}).options()
		require.ErrorContains(t, err, "-snapshot is not valid with -migrate up")
	})

	t.Run("unknown command lists the valid ones", func(t *testing.T) {
		_, err := (&migrateFlags{command: "migrat"}).options()
		require.ErrorContains(t, err, "unknown -migrate")
		require.ErrorContains(t, err, "up|down|status|verify|adopt")
	})
}

// TestMigrateUpBootstrapsEmptyDatabasePG 是「空库跑一次 up 就够」的完整证据，也是
// 「**空库也会被拒**」在真实迁移集上唯一的 bearer（spec probe-facts-only §8.2 F5）：
//
//	① 空库 + 普通 up ⇒ 非 0 退出、错误含 -allow-contract、业务表 0、账本表不存在；
//	② 空库 + 带 -allow-contract ⇒ 全部迁移落地 = 53 张业务表 + 账本 24 行 + 八张
//	   父表的当日/明日分区；再跑一次不产生任何变化。
//
// 为什么 ① 必须在前：head 里有本树三条 contract（0011、0013、0024），contract 闸门在
// **任何写入之前**整批拒绝——全新安装同样要显式 -allow-contract（`--set
// migrations.job.enabled=false` 不等于迁移，见 deploy/helm/README.md）。只说「能建」
// 就漏掉了这条唯一的真实证据。
//
// 表数写成常量而不是用 migrate.Head()：这条用例钉的是「up 之后库里有几张业务表」
// 这个**事实**，用 head 号推算会让它变成同义反复（新增迁移时它不会红，而那正是
// 需要人看一眼的时刻）。账本行数同理不能写 int(head)：版本号未必连续。
func TestMigrateUpBootstrapsEmptyDatabasePG(t *testing.T) {
	ctx := context.Background()
	db, dsn := openProbeDBWithDSN(t)
	pool := pgtest.OpenPool(t, dsn)

	// ① 空库 + 普通 up 被 contract 闸门整批拒绝。
	_, err := migrateUp(ctx, db, nil, migrate.UpOptions{})
	require.Error(t, err, "空库 + 普通 up 必须被拒（head 含 contract 0011/0013/0024）")
	require.ErrorContains(t, err, "contract migration")
	require.ErrorContains(t, err, "-allow-contract",
		"拒绝文案必须指名真实的 flag：全新安装的运维照着抄就要能跑")
	require.Zero(t, countBusinessTables(t, db), "被拒的 up 不得建任何业务表")
	require.False(t, relationExists(t, db, catalog.ControlTable), "拒绝发生在建账本之前")
	require.NotZero(t, runMigrateUp(ctx, db, pool, nil, migrateOptions{Command: migrateCmdUp}),
		"CLI 层同样必须非 0 退出")

	// ② 带 -allow-contract：全部迁移落地。
	require.Equal(t, 0, runMigrateUp(ctx, db, pool, nil, migrateOptions{Command: migrateCmdUp, AllowContract: true}))

	head, _ := migrate.Head()
	require.Equal(t, 53, countBusinessTables(t, db),
		"全部迁移建 53 张业务表（27 ent + 8 分区父表（含 0021 的 usage_org_group_hourly 分区父表）+ 2 静态表 + 0007 的 probe_rules/probe_rule_state（+2）+ 0008 的 account_conditions（+1）+ 0009 的 group_price_overrides/group_price_override_rules（+2）+ 0017 的 organizations/org_members/org_group_assignments（+3）+ 0019 的 org_wallets/org_balance_logs（+2）+ 0020 的 org_invites/org_audit_log（+2）+ 0023 的 subscription_plans/subscriptions/subscription_cycles/subscription_events（+4，是最后一批新表）；0002 只拆索引、0004/0005/0006/0008/0010/0012/0014/0015/0018/0019/0020 的加列与 0011/0013 的删列都不改表数，0016 是纯数据迁移、0022/0024 只加索引与约束（不改表数）、分区实例不计入本数）")
	require.Equal(t, 24, countRows(t, db, catalog.ControlTable),
		"账本恰 24 行（0001/0002/0003/0004/0005/0006 tier-force/0007 probe_rules/0008 probe_observer/0009 group_price_overrides/0010 probe_rule_threshold/0011 probe_legacy_contract/0012 probe_rule_labels/0013 probe_threshold_contract/0014 price_cache_ttl/0015 usage_log_cache_ttl/0016 money_unit_scale/0017 org_policy/0018 usage_log_payer/0019 org_funds/0020 org_invites/0021 org_reports/0022 wallet_active_grant_index/0023 subscription_core/0024 subscription_contract）")
	requirePartitionHorizon(t, db)

	// 幂等：第二次 up 不应用任何版本，也不改变对象数（已应用的 contract 不再拦）。
	require.Equal(t, 0, runMigrateUp(ctx, db, pool, nil, migrateOptions{Command: migrateCmdUp}))
	require.Equal(t, 53, countBusinessTables(t, db))
	require.Equal(t, 24, countRows(t, db, catalog.ControlTable))

	ledger, err := migrate.Status(ctx, db)
	require.NoError(t, err)
	require.Len(t, ledger.Applied, 24, "账本必须覆盖全部嵌入迁移（版本号最高的那行就是 head）")
	require.Equal(t, head, ledger.Applied[len(ledger.Applied)-1].Version, "最后一行就是 head")
	require.Empty(t, ledger.Pending)
	require.Empty(t, ledger.Mismatches)
}

func TestMigrateUpTargetPartitionsPG(t *testing.T) {
	ctx := t.Context()
	db, dsn := openProbeDBWithDSN(t)
	pool := pgtest.OpenPool(t, dsn)
	for _, target := range []int64{1, 2, 3, 15, 16, 16, 19, 20, 21, 21, 22, 23, 23} {
		code := runMigrateUp(ctx, db, pool, nil, migrateOptions{Command: migrateCmdUp, AllowContract: true, Target: target})
		require.Zero(t, code, "target=%d", target)
		verdict, err := migrate.Verify(ctx, db)
		require.NoError(t, err)
		require.Equal(t, target, verdict.DBHead)
		require.EqualValues(t, target, countRows(t, db, catalog.ControlTable))
		day := time.Now().UTC().Format("20060102")
		for _, parent := range catalog.PartitionParents {
			expected := relationExists(t, db, "public."+parent)
			require.Equal(t, expected, relationExists(t, db, "public."+parent+"_"+day), "target=%d parent=%s", target, parent)
		}
	}
	requirePartitionHorizon(t, db)
	for _, version := range []int64{23, 22, 21} {
		require.Zero(t, runMigrateDown(ctx, db, migrateOptions{Command: migrateCmdDown, AllowDestructive: true}))
		verdict, err := migrate.Verify(ctx, db)
		require.NoError(t, err)
		require.Equal(t, version-1, verdict.DBHead, "down 只能退一版")
	}
}

func TestMigrateUpNoOpUsesActualVersionPG(t *testing.T) {
	ctx := t.Context()
	db, dsn := openProbeDBWithDSN(t)
	pool := pgtest.OpenPool(t, dsn)
	// 直接 Up 到 0021：只有父表。较低 target 不降级，仍要补齐 0021 的分区。
	_, err := migrate.Up(ctx, db, migrate.UpOptions{Target: 21, AllowContract: true})
	require.NoError(t, err)
	opt := migrateOptions{Command: migrateCmdUp, Target: 1}
	require.Zero(t, runMigrateUp(ctx, db, pool, nil, opt))
	requirePartitionHorizon(t, db)
	_, err = db.ExecContext(ctx, `ALTER TABLE public.usage_org_group_hourly RENAME TO missing_parent`)
	require.NoError(t, err)
	require.NotZero(t, runMigrateUp(ctx, db, pool, nil, opt), "账本已到 0021，缺父表不能静默跳过")
	require.Equal(t, 21, countRows(t, db, catalog.ControlTable))
}

// 两个入口都必须在真实 down 前拒绝；比对完整账本，而不只是剩余行数。
func requireRollbackRefused(t *testing.T, db *sql.DB, version int64, cause string) {
	t.Helper()
	ctx := t.Context()
	before, err := migrate.Status(ctx, db)
	require.NoError(t, err)
	require.Equal(t, version, before.Applied[len(before.Applied)-1].Version)
	_, err = migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
	require.ErrorContains(t, err, cause)
	require.NotZero(t, runMigrateDown(ctx, db, migrateOptions{Command: migrateCmdDown, AllowDestructive: true}))
	after, err := migrate.Status(ctx, db)
	require.NoError(t, err)
	require.Equal(t, before.Applied, after.Applied)
	var balance int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT balance FROM public.users WHERE id=1`).Scan(&balance))
	require.EqualValues(t, 567890, balance)
}

func TestMigrateDownMoneyUnitQuotaPG(t *testing.T) {
	ctx := t.Context()
	db := openProbeDB(t)
	_, err := migrate.Up(ctx, db, migrate.UpOptions{Target: 16, AllowContract: true})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO public.users (id,email,password_hash,balance,created_at,updated_at)
		VALUES (1,'fixture@example.com','fixture',567890,now(),now());
		INSERT INTO public.groups (id,name,protocol_convert,created_at,updated_at) VALUES (1,'sample','{}'::jsonb,now(),now());
		INSERT INTO public.keys (name,key_raw,group_id,user_id,quota,quota_used,created_at,updated_at) VALUES
		('test','fixture',1,1,600,0,now(),now()), ('unlimited','zero',1,1,0,0,now(),now())`)
	require.NoError(t, err)
	for _, quota := range []int64{600, 1, 9999} {
		_, err = db.ExecContext(ctx, `UPDATE public.keys SET quota=$1 WHERE name='test'`, quota)
		require.NoError(t, err)
		requireRollbackRefused(t, db, 16, "quota")
		var got int64
		require.NoError(t, db.QueryRowContext(ctx, `SELECT quota FROM public.keys WHERE name='test'`).Scan(&got))
		require.Equal(t, quota, got)
	}
	_, err = db.ExecContext(ctx, `UPDATE public.keys SET quota=10000 WHERE name='test'`)
	require.NoError(t, err)
	res, err := migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.EqualValues(t, 15, res.Head)
	var finite, unlimited int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT (SELECT quota FROM public.keys WHERE name='test'),
		(SELECT quota FROM public.keys WHERE name='unlimited')`).Scan(&finite, &unlimited))
	require.EqualValues(t, 1, finite)
	require.Zero(t, unlimited)
}

func TestPGOrgRollbackPrecondition(t *testing.T) {
	ctx := t.Context()
	db, dsn := openProbeDBWithDSN(t)
	_, err := migrate.Up(ctx, db, migrate.UpOptions{Target: 20, AllowContract: true})
	require.NoError(t, err)
	repos, err := repository.NewWithoutMigrate(ctx, entsql.OpenDB(dialect.Postgres, db), pgtest.OpenPool(t, dsn))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO public.users (id,email,password_hash,balance,created_at,updated_at)
		VALUES (1,'fixture@example.com','fixture',567890,now(),now())`)
	require.NoError(t, err)
	org, err := repos.CreateOrganization(ctx, "active", 1)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE public.org_wallets SET balance=100 WHERE org_id=$1`, org.ID)
	require.NoError(t, err)
	// 有活跃组织也不拦 0020 → 0019；再退一步才会删钱包。
	res, err := migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.EqualValues(t, 19, res.Head)
	requireRollbackRefused(t, db, 19, "active_orgs=1 unsettled_org_rows=0")
	require.Equal(t, 1, countRows(t, db, "org_wallets"))

	disabled, active := domain.OrgStatusDisabled, domain.OrgStatusActive
	_, err = repos.PatchOrganization(ctx, org.ID, nil, &disabled)
	require.NoError(t, err)
	day := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, repos.EnsureUsageLogPartitions(ctx, day, day))
	kind := "org"
	require.NoError(t, repos.Usages.InsertBatch(ctx, []*domain.UsageLog{{
		RequestID: "unsettled", UserID: 1, Format: domain.FormatOpenAIChat, ErrorType: domain.ErrNone,
		Cost: 10, PayerKind: &kind, PayerID: &org.ID, CreatedAt: day,
	}}))
	requireRollbackRefused(t, db, 19, "active_orgs=0 unsettled_org_rows=1")
	settled, err := repos.SettleOrgBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, settled.Marked, "拒绝后待结算行必须原样留给组织车道")
	require.Len(t, settled.Wallets, 1)
	require.EqualValues(t, 90, settled.Wallets[0].Balance, "拒绝回滚不得更改钱包或待扣金额")

	_, err = repos.PatchOrganization(ctx, org.ID, nil, &active)
	require.NoError(t, err)
	requireRollbackRefused(t, db, 19, "active_orgs=1 unsettled_org_rows=0")
	_, err = repos.PatchOrganization(ctx, org.ID, nil, &disabled)
	require.NoError(t, err)
	res, err = migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.EqualValues(t, 18, res.Head)
	require.False(t, relationExists(t, db, "public.org_wallets"))
}

// TestMigrateUpRefusesContractWithoutOptInPG 是 CLI 层的 contract 闸门证据：拒绝
// 发生在**任何写入之前**——探针表没建、账本表都没建。
func TestMigrateUpRefusesContractWithoutOptInPG(t *testing.T) {
	ctx := context.Background()
	db := openProbeDB(t)

	fsys := fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe_expand (id bigint PRIMARY KEY);\n")},
		"migrations/0002_cleanup_contract.up.sql": &fstest.MapFile{Data: []byte(
			"DROP TABLE public.probe_expand;\n")},
	}

	_, err := migrateUp(ctx, db, fsys, migrate.UpOptions{})
	require.ErrorContains(t, err, "refusing to apply 1 contract migration")
	require.ErrorContains(t, err, "-allow-contract", "拒绝文案必须指名真实的 flag（运维照着抄就要能跑）")

	require.False(t, relationExists(t, db, "probe_expand"), "被拒的 up 必须一行都没应用")
	require.False(t, relationExists(t, db, catalog.ControlTable), "拒绝发生在建账本之前")
}

// TestMigrateUpFailsFastOnLockTimeoutPG 是锁预算的证据：另一个会话持 ACCESS
// EXCLUSIVE 时，up 不在 DDL 上排队堵表，而是 3s 内失败退出并说明"另一事务持锁、
// 稍后重跑"。
func TestMigrateUpFailsFastOnLockTimeoutPG(t *testing.T) {
	ctx := context.Background()
	db := openProbeDB(t)

	fsys := fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe_lock (id bigint PRIMARY KEY);\n")},
		"migrations/0002_probe_next.up.sql": &fstest.MapFile{Data: []byte(
			"ALTER TABLE public.probe_lock ADD COLUMN note varchar NULL;\n")},
	}
	_, err := migrateUp(ctx, db, fsys, migrate.UpOptions{Target: 1})
	require.NoError(t, err)

	// 另一个会话拿住 ACCESS EXCLUSIVE（LOCK TABLE 在返回时锁已在手：不需要 sleep
	// 去"等它拿到"）。
	locker, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = locker.Rollback() }()
	_, err = locker.ExecContext(ctx, "LOCK TABLE public.probe_lock IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)

	// 这条用例自带 10s deadline：变异（删掉 SET LOCAL lock_timeout）时它必须在
	// 10s 内以「可读错误」返回，而不是把整包拖到 go test 的 20 分钟超时——那种红
	// 只有一行 action timed out，看不出是哪条迁移在等锁。
	lockCtx, lockCancel := context.WithTimeout(ctx, 10*time.Second)
	defer lockCancel()
	started := time.Now()
	_, err = migrateUp(lockCtx, db, fsys, migrate.UpOptions{})
	elapsed := time.Since(started)

	require.Error(t, err)
	require.Less(t, elapsed, 12*time.Second, "锁等待必须有界：默认 60s 的 advisory 超时不是这条路径的上限")
	require.ErrorContains(t, err, "lock not acquired within lock_timeout=3s")
	require.ErrorContains(t, err, "retry later")
	require.Greater(t, elapsed, time.Second, "必须真的等过 lock_timeout，而不是因为别的原因立刻失败")
}

// TestMigrateUpCLIHonoursAllowContractFlag 是 CLI 层的 contract 接线证据：runMigrateUp
// 必须把 migrateOptions.AllowContract 真的传进 UpOptions。
//
// 为什么要单独一条：库函数层面的 TestMigrateUpRefusesContractWithoutOptInPG
// 证明的是 migrate.Up 的闸门，证不了「flag → 选项」这一段——把
// runMigrateUp 里的 AllowContract 写成常量的话，那条用例依旧全绿。
func TestMigrateUpCLIHonoursAllowContractFlag(t *testing.T) {
	ctx := context.Background()
	db, dsn := openProbeDBWithDSN(t)
	pool := pgtest.OpenPool(t, dsn)
	fsys := fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe_expand (id bigint PRIMARY KEY);\n")},
		"migrations/0002_cleanup_contract.up.sql": &fstest.MapFile{Data: []byte(
			"DROP TABLE public.probe_expand;\n")},
	}

	// 不带 -allow-contract（默认）：非 0 退出，且一行都没应用。
	exit := runMigrateUp(ctx, db, pool, fsys, migrateOptions{Command: migrateCmdUp})
	require.NotZero(t, exit, "contract 默认拒跑时 CLI 必须非 0 退出")
	require.False(t, relationExists(t, db, "probe_expand"), "被拒的 up 必须一行都没应用")
	require.False(t, relationExists(t, db, catalog.ControlTable), "拒绝发生在建账本之前")

	// 带 -allow-contract：两版都应用（contract 真的跑了，所以探针表被 DROP）。
	exit = runMigrateUp(ctx, db, pool, fsys, migrateOptions{Command: migrateCmdUp, AllowContract: true})
	require.Zero(t, exit, "-allow-contract 必须把选项传到 UpOptions")
	require.Equal(t, 2, countRows(t, db, catalog.ControlTable), "两个版本都应计入账本")
	require.False(t, relationExists(t, db, "probe_expand"), "contract 迁移必须真的执行")
}

// TestEnsureAllTablePartitionsRequiresMigratedParentsPG 钉住「父表由迁移建」这条
// 结构性约束：空库上补分区必须报错并指向 `c3api -migrate up`，而不是自己把父表
// 建出来（那会形成第二建表真相，让"跑过迁移的库"与"启动随手建的库"不可区分）。
func TestEnsureAllTablePartitionsRequiresMigratedParentsPG(t *testing.T) {
	ctx := context.Background()
	db, dsn := openProbeDBWithDSN(t)
	pool := pgtest.OpenPool(t, dsn)
	repos, err := repository.NewWithoutMigrate(ctx, entsql.OpenDB(dialect.Postgres, db), pool)
	require.NoError(t, err)

	now := time.Now().UTC()
	err = repos.EnsureAllTablePartitions(ctx, now, now.Add(24*time.Hour))
	require.ErrorContains(t, err, "run `c3api -migrate up`")
	require.ErrorContains(t, err, "usage_logs", "报错必须指名第一张缺失的父表")
	require.False(t, relationExists(t, db, "usage_logs"), "启动/补分区路径不得建父表")
}

// countBusinessTables 数 public 下的业务表（排除账本与分区实例）。
func countBusinessTables(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(
		`SELECT count(*) FROM pg_class c JOIN pg_namespace ns ON ns.oid = c.relnamespace
		 WHERE ns.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition AND c.relname <> $1`,
		catalog.ControlTable).Scan(&n))
	return n
}

func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM public.`+table).Scan(&n))
	return n
}

// requirePartitionHorizon 断言各组的当日/明日分区齐备（八张父表按日；静态表不过日）。
// usage_org_group_hourly（P5 fix round1 F1 起按天分区）与 usage_stats/
// usage_entity_stats 同一机制：父表由 0021 迁移建，日分区由 up 退出前的
// EnsurePartitionsAtVersion 预建。
func requirePartitionHorizon(t *testing.T, db *sql.DB) {
	t.Helper()
	now := time.Now().UTC()
	for _, table := range []string{
		"usage_logs", "err_logs", "attempt_logs", "usage_stats", "usage_entity_stats",
		"routing_quality_fact", "routing_flow_fact", "usage_org_group_hourly",
	} {
		for _, day := range []time.Time{now, now.Add(24 * time.Hour)} {
			name := "public." + table + "_" + day.Format("20060102")
			require.True(t, relationExists(t, db, name), "缺分区 %s（up 退出前必须补齐该版本的分区）", name)
		}
	}
	require.True(t, relationExists(t, db, "routing_flow_snapshot_state"), "静态快照表由 0001 建")
}

// relationExists 判断 public 下的关系是否存在（按完整名，含 schema 前缀）。
func relationExists(t *testing.T, db *sql.DB, qualified string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, db.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, qualified).Scan(&ok))
	return ok
}

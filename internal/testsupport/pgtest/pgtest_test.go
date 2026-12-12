// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package pgtest_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"

	// Registers pgtest's repository-dependent hooks (template migration and the
	// per-clone day-partition top-up).
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// attemptOrdinalAlterFixture 0003 末尾那条给 err_logs 加列的 ALTER（夹具里被去掉
// 的那一条，逐字与迁移文件一致——不一致就什么也没去掉，require.NotEqual 会红）。
const attemptOrdinalAlterFixture = "ALTER TABLE public.err_logs ADD COLUMN attempt_ordinal smallint NULL;"

func skipNoPG(t *testing.T) {
	t.Helper()
	pgtest.DSN(t) // 统一闸门：TEST_REQUIRE_PG=1 时缺 DSN 直接失败
}

// openMaint opens a raw connection to the maintenance database so the tests can
// inspect/modify template databases directly.
func openMaint(t *testing.T) *pgx.Conn {
	t.Helper()
	u, err := url.Parse(pgtest.DSN(t))
	require.NoError(t, err)
	maint := os.Getenv("C3API_TEST_MAINT_DB")
	if maint == "" {
		maint = "postgres"
	}
	u.Path = "/" + maint
	conn, err := pgx.Connect(context.Background(), u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// templateReadyMarker mirrors pgtest's unexported marker value so the tests can
// assert the marker the production code writes without exporting it.
const templateReadyMarker = "pgtest:template-ready"

// newProbeTemplate creates the named probe database empty (no marker) and
// registers its cleanup. Rebuild tests must drive pgtest through a
// C3API_TEST_TEMPLATE override pointing at a dedicated probe name: under
// go test -p other packages may be cloning the shared current-hash template
// concurrently, so those tests must never DROP/recreate it (spec §7/A8).
func newProbeTemplate(t *testing.T, raw *pgx.Conn, name string) {
	t.Helper()
	ctx := context.Background()
	_, err := raw.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	require.NoError(t, err)
	_, err = raw.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = raw.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
}

// templateComment reads a database's comment (the readiness marker); an unmarked
// database yields the zero sql.NullString (Valid == false).
func templateComment(t *testing.T, raw *pgx.Conn, name string) sql.NullString {
	t.Helper()
	var c sql.NullString
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT shobj_description(oid, 'pg_database') FROM pg_database WHERE datname = $1`, name).Scan(&c))
	return c
}

// setTemplateMarker writes the readiness marker, standing in for a completed
// build when a test hand-builds a template.
func setTemplateMarker(t *testing.T, raw *pgx.Conn, name string) {
	t.Helper()
	_, err := raw.Exec(context.Background(),
		"COMMENT ON DATABASE "+name+" IS '"+templateReadyMarker+"'")
	require.NoError(t, err)
}

// TestCloneIdempotentIsolated pins the per-test clone contract: repeated Clone
// calls return the same DSN, and CloneEmpty gives an independent, unmigrated
// database.
func TestCloneIdempotentIsolated(t *testing.T) {
	skipNoPG(t)
	dsn1 := pgtest.Clone(t)
	dsn2 := pgtest.Clone(t)
	require.Equal(t, dsn1, dsn2, "Clone must be idempotent per test")

	emptyDSN := pgtest.CloneEmpty(t)
	require.NotEqual(t, dsn1, emptyDSN, "CloneEmpty is a separate database")

	ctx := context.Background()
	migrated := pgtest.OpenPool(t, dsn1)
	empty := pgtest.OpenPool(t, emptyDSN)

	var inMigrated bool
	require.NoError(t, migrated.QueryRow(ctx,
		`SELECT to_regclass('public.users') IS NOT NULL`).Scan(&inMigrated))
	require.True(t, inMigrated, "Clone is migrated from the template")

	var inEmpty bool
	require.NoError(t, empty.QueryRow(ctx,
		`SELECT to_regclass('public.users') IS NOT NULL`).Scan(&inEmpty))
	require.False(t, inEmpty, "CloneEmpty carries no migrated tables")

	// The two clones are independent databases: an object created in one is
	// invisible from the other.
	_, err := migrated.Exec(ctx, `CREATE TABLE iso_probe(id int)`)
	require.NoError(t, err)
	var probeInEmpty bool
	require.NoError(t, empty.QueryRow(ctx,
		`SELECT to_regclass('public.iso_probe') IS NOT NULL`).Scan(&probeInEmpty))
	require.False(t, probeInEmpty, "clones must be mutually invisible")
}

// dsnFor rewrites the configured DSN's database name, mirroring how pgtest
// addresses its template and clone databases.
func dsnFor(t *testing.T, db string) string {
	t.Helper()
	u, err := url.Parse(pgtest.DSN(t))
	require.NoError(t, err)
	u.Path = "/" + db
	return u.String()
}

// TestCloneTopsUpDayPartitionsFromStaleTemplate pins acceptance A5/A6: a
// template carries only the day partitions that existed when it was built, and
// a template marked ready is reused while its source hash is unchanged. A clone
// made from a template built on an earlier day must therefore have today's
// partition created for it by the per-clone top-up (CloneEmpty skips that step,
// so this exercises the Clone path).
func TestCloneTopsUpDayPartitionsFromStaleTemplate(t *testing.T) {
	skipNoPG(t)
	ctx := context.Background()
	m := openMaint(t)

	// Build a template that is already a couple of days old: all eight partitioned
	// parents carry partitions for (now-2) and (now-1) only, never today's. This
	// stands in for a reusable template whose source hash has not changed since it
	// was built. The fixture must be faithful: production tops a clone up through
	// the single entry, which refuses to run when any of the registered parents is
	// missing (spec §2.7), so a template with only four groups would be a shape
	// production can never produce.
	staleName := "c3api_test_template_staleprobe"
	_, err := m.Exec(ctx, "DROP DATABASE IF EXISTS "+staleName+" WITH (FORCE)")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = m.Exec(context.Background(), "DROP DATABASE IF EXISTS "+staleName+" WITH (FORCE)")
	})
	_, err = m.Exec(ctx, "CREATE DATABASE "+staleName)
	require.NoError(t, err)

	sqlDB, err := sql.Open("pgx", dsnFor(t, staleName))
	require.NoError(t, err)
	repo, err := repository.New(entsql.OpenDB(dialect.Postgres, sqlDB), false)
	require.NoError(t, err)
	past := time.Now().UTC().AddDate(0, 0, -2)
	require.NoError(t, repo.EnsureUsageLogPartitioned(ctx, past))
	require.NoError(t, repo.EnsureErrLogPartitioned(ctx, past))
	require.NoError(t, repo.EnsureUsageStatsPartitioned(ctx, past))
	require.NoError(t, repo.EnsureUsageEntityStatsPartitioned(ctx, past))
	// usage_org_group_hourly（P5 fix round1 F1 起按天分区；父表由 0020 迁移建）也在
	// `EnsureAllTablePartitions` 的巡检清单里，所以「完整旧模板」必须带上它。它的两个
	// FK 指向 organizations / "groups"，而本夹具是手搭的分区表集合、没有这两张业务
	// 基表 ⇒ 先建两张 **stub** 基表（只有被引用的 id 列，恰好满足 FK），再用测试自举
	// 入口建它与它的历史分区。本用例只证明「克隆时补建当日分区」，业务表形状不在此
	// 断言（0020 的分区父表形状由 Test0020UpDownSQLPinned + runner_pg_test 钉住）。
	for _, stub := range []string{
		`CREATE TABLE public.organizations (id bigint PRIMARY KEY)`,
		`CREATE TABLE public."groups" (id bigint PRIMARY KEY)`,
	} {
		_, err = sqlDB.ExecContext(ctx, stub)
		require.NoError(t, err)
	}
	require.NoError(t, repo.EnsureUsageOrgGroupPartitioned(ctx, past))
	// attempt_logs 的**父表**在生产里由 0003 迁移建（bootstrap 不建它：父表只
	// 能来自迁移，见 partition.go 的 EnsureAllTablePartitions 注释）。夹具执行
	// 那份迁移文件的建表/序列/索引文本——本用例要证明的是「克隆时的日分区补建」，
	// 不是「谁建的父表」。
	//
	// 唯一被去掉的是 0003 末尾那条 `ALTER TABLE err_logs ADD COLUMN attempt_ordinal`：
	// 上面的 EnsureErrLogPartitioned 已经产出**当前形状**（bootstrap 自身会补这一
	// 列，见 partition.go 的 errLogAttemptOrdinalDDL），再执行一次就是 42701。
	// 迁移侧与自举侧的同源性由 migrations_ddl_internal_test 的
	// TestErrLogAttemptOrdinalDDLMatchesMigration 逐字锚，不靠这里重复执行。
	migrationSQL, err := os.ReadFile(filepath.Join("..", "..", "db", "migrate", "migrations", "0003_attempt_logs.up.sql"))
	require.NoError(t, err)
	fixtureSQL := strings.ReplaceAll(string(migrationSQL), attemptOrdinalAlterFixture, "")
	require.NotEqual(t, string(migrationSQL), fixtureSQL, "夹具必须真的去掉了那条 ALTER（防断言空转）")
	_, err = sqlDB.ExecContext(ctx, fixtureSQL)
	require.NoError(t, err)
	require.NoError(t, repo.Partitions.EnsureAttemptLogPartitions(ctx, past, past.AddDate(0, 0, 1)))
	require.NoError(t, repo.Partitions.EnsureRoutingPartitions(ctx, past))
	// Leave no resident connection on the template before cloning from it.
	require.NoError(t, sqlDB.Close())

	// Mark the hand-built template ready, standing in for a complete old
	// template built before today: Clone must REUSE it (marker present) and only
	// top up today's partitions on the clone, not rebuild it.
	setTemplateMarker(t, m, staleName)
	var oidBefore uint32
	require.NoError(t, m.QueryRow(ctx,
		`SELECT oid FROM pg_database WHERE datname = $1`, staleName).Scan(&oidBefore))

	// Point pgtest at the stale template and clone from it.
	t.Setenv("C3API_TEST_TEMPLATE", staleName)
	dsn := pgtest.Clone(t)

	var oidAfter uint32
	require.NoError(t, m.QueryRow(ctx,
		`SELECT oid FROM pg_database WHERE datname = $1`, staleName).Scan(&oidAfter))
	require.Equal(t, oidBefore, oidAfter, "a marked template must be reused, not rebuilt")

	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	today := time.Now().UTC().Format("20060102")
	for _, tbl := range []string{"usage_logs", "err_logs", "attempt_logs", "usage_stats", "usage_entity_stats", "routing_quality_fact", "routing_flow_fact", "usage_org_group_hourly"} {
		var ok bool
		require.NoError(t, conn.QueryRow(ctx,
			`SELECT to_regclass($1) IS NOT NULL`, "public."+tbl+"_"+today).Scan(&ok))
		require.True(t, ok, "clone must carry today's %s partition (daily top-up)", tbl)
	}
}

// TestTemplateReusedAcrossClones pins that an existing template is reused rather
// than rebuilt: each of two independent clones (each created inside its own
// subtest, so each re-enters ensureTemplate) leaves the template's OID unchanged.
func TestTemplateReusedAcrossClones(t *testing.T) {
	skipNoPG(t)
	name, err := pgtest.TemplateName()
	require.NoError(t, err)
	m := openMaint(t)
	ctx := context.Background()

	var oids []uint32
	cloneAndRecordOID := func(t *testing.T) {
		pgtest.Clone(t) // builds the template on the first call, reuses it after
		var oid uint32
		require.NoError(t, m.QueryRow(ctx,
			`SELECT oid FROM pg_database WHERE datname = $1`, name).Scan(&oid))
		oids = append(oids, oid)
	}
	t.Run("first clone builds or reuses", cloneAndRecordOID)
	t.Run("second clone reuses", cloneAndRecordOID)

	require.Len(t, oids, 2)
	require.NotZero(t, oids[0])
	require.Equal(t, oids[0], oids[1], "a ready template must be reused, not rebuilt")

	// Reuse hinges on the marker: the template the second Clone reused must
	// carry it.
	marker := templateComment(t, m, name)
	require.True(t, marker.Valid, "a reused template must be marked ready")
	require.Equal(t, templateReadyMarker, marker.String)
}

// TestTemplateRebuiltWhenIncomplete pins acceptance A1: an empty template (the
// name exists, nothing was migrated, no marker) is not reused. Clone rebuilds
// it, so the clone carries the migrated schema and the template ends up marked
// ready. It drives pgtest through a dedicated probe name (spec §7/A8): the
// shared current-hash template belongs to every parallel package and must never
// be dropped here.
func TestTemplateRebuiltWhenIncomplete(t *testing.T) {
	skipNoPG(t)
	ctx := context.Background()
	raw := openMaint(t)

	const probe = "c3api_test_template_readiness_probe"
	newProbeTemplate(t, raw, probe)

	t.Setenv("C3API_TEST_TEMPLATE", probe)
	dsn := pgtest.Clone(t)

	pool := pgtest.OpenPool(t, dsn)
	var hasUsers bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT to_regclass('public.users') IS NOT NULL`).Scan(&hasUsers))
	require.True(t, hasUsers, "an empty template must be rebuilt into a migrated one")

	marker := templateComment(t, raw, probe)
	require.True(t, marker.Valid, "the rebuilt template must be marked ready")
	require.Equal(t, templateReadyMarker, marker.String)
}

// TestTemplateRebuiltWhenWrongMarker pins acceptance A3: a template whose marker
// is present but wrong (a stale or foreign comment) is rebuilt, not reused.
func TestTemplateRebuiltWhenWrongMarker(t *testing.T) {
	skipNoPG(t)
	ctx := context.Background()
	raw := openMaint(t)

	const probe = "c3api_test_template_readiness_wrongmarker_probe"
	newProbeTemplate(t, raw, probe)
	_, err := raw.Exec(ctx, "COMMENT ON DATABASE "+probe+" IS 'stale'")
	require.NoError(t, err)

	t.Setenv("C3API_TEST_TEMPLATE", probe)
	dsn := pgtest.Clone(t)

	pool := pgtest.OpenPool(t, dsn)
	var hasUsers bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT to_regclass('public.users') IS NOT NULL`).Scan(&hasUsers))
	require.True(t, hasUsers, "a wrong marker must trigger a rebuild")

	marker := templateComment(t, raw, probe)
	require.True(t, marker.Valid, "the rebuilt template must be marked ready")
	require.Equal(t, templateReadyMarker, marker.String)
}

// TestTemplateMarkerNotInheritedByClone pins acceptance A4: the readiness marker
// is a database COMMENT, and CREATE DATABASE ... TEMPLATE gives the clone a
// fresh oid with no comment, so a clone is never itself mistaken for a ready
// template.
func TestTemplateMarkerNotInheritedByClone(t *testing.T) {
	skipNoPG(t)
	ctx := context.Background()

	dsn := pgtest.Clone(t) // ensures the current template is built and marked
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	var comment sql.NullString
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT shobj_description(oid, 'pg_database') FROM pg_database WHERE datname = current_database()`).Scan(&comment))
	require.False(t, comment.Valid, "a clone must not inherit the template's readiness marker")
}

// TestOpenPoolMaxConns pins the pool ceiling (dbPoolMax = 4).
func TestOpenPoolMaxConns(t *testing.T) {
	skipNoPG(t)
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	require.Equal(t, int32(4), pool.Config().MaxConns)
	require.Equal(t, "5s", pool.Config().ConnConfig.RuntimeParams["lock_timeout"])
}

// TestSweepStaleTemplates pins that sweep drops only template databases whose
// name differs from the current one, and never the current template.
func TestSweepStaleTemplates(t *testing.T) {
	skipNoPG(t)
	pgtest.Clone(t) // ensure the current template exists
	ctx := context.Background()
	m := openMaint(t)

	stale := "c3api_test_template_000000000000"
	_, err := m.Exec(ctx, `DROP DATABASE IF EXISTS `+stale+` WITH (FORCE)`)
	require.NoError(t, err)
	_, err = m.Exec(ctx, `CREATE DATABASE `+stale)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = m.Exec(context.Background(), `DROP DATABASE IF EXISTS `+stale+` WITH (FORCE)`)
	})

	dropped, err := pgtest.SweepStaleTemplates(ctx)
	require.NoError(t, err)
	require.Contains(t, dropped, stale)

	current, err := pgtest.TemplateName()
	require.NoError(t, err)
	require.NotContains(t, dropped, current, "sweep must keep the current template")

	var exists bool
	require.NoError(t, m.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, stale).Scan(&exists))
	require.False(t, exists, "stale template must be gone")
}

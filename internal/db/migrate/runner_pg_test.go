// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate/catalog"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// PG 用例（T1/T4/T7/T8）：全部真跑本地 PG（pgtest.CloneEmpty 给一个空库），
// PG 测试 DSN 未设置时 skip（pgtest 统一约定）。

// newEmptyDB 在私有空库上开一个 *sql.DB（runner 需要真正的连接池语义：
// 专用连接持锁 + 多条并发连接）。
func newEmptyDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := pgtest.CloneEmpty(t)
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.PingContext(context.Background()))
	return db
}

func TestOrderCheckoutExpiryMigrationPG(t *testing.T) {
	require.Equal(t, int64(29), RequiredVersion)
	ctx := t.Context()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{Target: 26, AllowContract: true})
	require.NoError(t, err)
	require.False(t, relationColumnExists(t, db, "orders", "checkout_expires_at"))
	old, err := Verify(ctx, db)
	require.NoError(t, err)
	require.Equal(t, ModeReadonly, Decide(old).Mode)
	execScript(t, db, `INSERT INTO public.orders
		(out_trade_no, user_id, provider, account_key, credit_milli, pay_minor, currency,
		 rate_micro, pay_type, created_at, expires_at)
		VALUES ('legacy', 1, 'epay_v2', 'old', 1000000000, 100, 'USD', 1000000, 'alipay',
		        '2026-08-01 00:00:00+00', '2026-08-01 00:30:00+00')`)

	up, err := Up(ctx, db, UpOptions{Target: 27})
	require.NoError(t, err)
	require.Equal(t, int64(26), up.From)
	require.Len(t, up.Applied, 1)
	require.Equal(t, PhaseExpand, up.Applied[0].Phase)
	verdict, err := Verify(ctx, db)
	require.NoError(t, err)
	require.True(t, verdict.Compatible(), strings.Join(verdict.Problems, "; "))
	require.Equal(t, ModeReadonly, Decide(verdict).Mode, "0027 已可读订单，但本二进制还需要 0028、0029")
	require.Equal(t, int64(27), verdict.DBHead)
	require.Equal(t, int64(24), verdict.DBContract)
	require.Equal(t, []int64{16, 25, 28}, NeedsZeroInstances())
	requireInt(t, db, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name='orders' AND column_name='checkout_expires_at'
		AND data_type='timestamp with time zone' AND is_nullable='YES' AND column_default IS NULL`, 1, "收银台截止时间可空且无默认值")
	const legacy = `SELECT count(*) FROM public.orders WHERE out_trade_no='legacy' AND provider='epay_v2' AND trade_no IS NULL
		AND expires_at='2026-08-01 00:30:00+00'`
	requireInt(t, db, legacy+` AND checkout_expires_at IS NULL`, 1, "历史订单不回填，不改原始寿命")

	down, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Equal(t, int64(26), down.Head)
	require.False(t, relationColumnExists(t, db, "orders", "checkout_expires_at"))
	requireInt(t, db, legacy, 1, "回退不改变历史订单")
}

// ROW EXCLUSIVE 模拟未提交写入：普通 SELECT 能越过它，但前置检查必须先等写方退出。
func TestRollbackPreconditionLockBudgetPG(t *testing.T) {
	for _, tc := range []struct {
		version int64
		table   string
	}{{16, "keys"}, {19, "organizations"}, {19, "usage_logs"}} {
		t.Run(tc.table, func(t *testing.T) {
			ctx := t.Context()
			db := newEmptyDB(t)
			_, err := Up(ctx, db, UpOptions{Target: tc.version, AllowContract: true})
			require.NoError(t, err)
			before := appliedVersions(t, db)
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			_, err = tx.ExecContext(ctx, `LOCK TABLE public.`+tc.table+` IN ROW EXCLUSIVE MODE`)
			require.NoError(t, err)
			deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, err = Down(deadline, db, DownOptions{AllowDestructive: true})
			require.ErrorContains(t, err, "precondition: lock not acquired within lock_timeout=3s")
			require.Equal(t, before, appliedVersions(t, db))
		})
	}
}

// probeFS 造一个最小的两版本迁移集：0001 建表，0002 由调用方决定（expand 或收缩）。
func probeFS(second string) fstest.MapFS {
	const first = `CREATE TABLE public.probe_items (
	id bigint NOT NULL,
	note varchar NOT NULL DEFAULT '',
	PRIMARY KEY (id)
);`
	return fstest.MapFS{
		"migrations/0001_probe.up.sql":      &fstest.MapFile{Data: []byte(first)},
		"migrations/0002_probe_next.up.sql": &fstest.MapFile{Data: []byte(second)},
	}
}

// oneUp 造一个只有一条 up 的迁移集（R2-1 的换行/BOM 用例用）。
func oneUp(name, body string) fstest.MapFS {
	return fstest.MapFS{"migrations/" + name: &fstest.MapFile{Data: []byte(body)}}
}

// contractFS 造「0001 expand + 0002/0003 contract」的收缩迁移集。
func contractFS() fstest.MapFS {
	return fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe_expand (id bigint PRIMARY KEY);\n" +
				"CREATE TABLE public.probe_pair (id bigint PRIMARY KEY);\n")},
		"migrations/0002_cleanup_contract.up.sql": &fstest.MapFile{Data: []byte(
			"DROP TABLE public.probe_expand;\n")},
		"migrations/0003_drop_pair_contract.up.sql": &fstest.MapFile{Data: []byte(
			"DROP TABLE public.probe_pair;\n")},
	}
}

func openCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM public.`+table).Scan(&n))
	return n
}

// relationExists 判断表是否还在（refused down 之后结构不能被动过）。
func relationExists(t *testing.T, db *sql.DB, table string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, db.QueryRow(`SELECT to_regclass('public.`+table+`') IS NOT NULL`).Scan(&ok))
	return ok
}

// appliedVersions 返回账本里的版本号（升序）。断言「哪一条被记账/被忘记」比数
// 行数精确：整批事务、顺序反了这类变异会把行数保持不变而版本集合变错。
func appliedVersions(t *testing.T, db *sql.DB) []int64 {
	t.Helper()
	rows, err := db.Query(`SELECT version FROM public.` + catalog.ControlTable + ` ORDER BY version`)
	require.NoError(t, err)
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var version int64
		require.NoError(t, rows.Scan(&version))
		out = append(out, version)
	}
	require.NoError(t, rows.Err())
	return out
}

// appliedMigrations 返回嵌入的迁移集里总共多少条（含 0001）。
//
// 它是「跑完后账本应当有几行」的判据：从迁移集直接数，不能写 int(head)——
// head 只是最高版本，版本号未必连续。
func appliedMigrationCount(t *testing.T, head int64) int {
	t.Helper()
	all, err := loadMigrations(migrationFS)
	require.NoError(t, err)
	count := 0
	for _, m := range all {
		require.LessOrEqual(t, m.Version, head, "嵌入的迁移不得高于 Head()")
		count++
	}
	return count
}

// migrationCountThrough 是「≤ v 的迁移条数」，用于收养到某一版之后核对账本行数。
//
// 不能复用 appliedMigrationCount：那条helper 顺带断言「嵌入的迁移不得高于 Head()」，
// 传一个 < head 的版本会让它把自己的守卫当成失败（它服务的是 head 口径）。
func migrationCountThrough(t *testing.T, v int64) int {
	t.Helper()
	all, err := loadMigrations(migrationFS)
	require.NoError(t, err)
	count := 0
	for _, m := range all {
		if m.Version <= v {
			count++
		}
	}
	return count
}

// headSnapshotTag 是「当前全部迁移跑完」的指纹 tag。
// 0001 快照仍然存在，但它是**老库收养基线**：只描述 0001 建出来的形状，
// 新迁移会在它之上追加对象，所以空库 Up 必须与 head 快照比。
func headSnapshotTag(t *testing.T) string {
	t.Helper()
	v, _ := Head()
	return fmt.Sprintf("%04d", v)
}

// lastAdoptable 返回最后可收养的版本及其快照 tag。0025、0028 与 0016 不同：停机且改变形状，
// 收养的正向用例必须把库建到对应版本，不能拿 head 的形状直接收养上一版。
func lastAdoptable(t *testing.T) (int64, string) {
	t.Helper()
	v, _ := Head()
	for _, z := range NeedsZeroInstances() {
		if z == v {
			v--
			break
		}
	}
	require.Positive(t, v, "head 前一版必须存在（否则没有可收养的版本）")
	return v, fmt.Sprintf("%04d", v)
}

// T1：空库 Up 后静态 manifest == 已提交的 head 快照；动态规则通过。
func TestUpMatchesHeadSnapshot(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	res, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	require.Equal(t, int64(0), res.From)
	head, _ := Head()
	require.Equal(t, head, res.To)
	require.Len(t, res.Applied, appliedMigrationCount(t, head))
	require.Equal(t, OriginExecuted, res.Applied[0].Origin)
	require.GreaterOrEqual(t, res.Applied[0].ExecutionMS, 0)

	started := time.Now()
	got, err := Inspect(ctx, db)
	require.NoError(t, err)
	dumpTook := time.Since(started)
	t.Logf("catalog dump of the full head schema: %s (%d static objects)", dumpTook.Round(time.Millisecond), len(got.Lines()))
	require.Less(t, dumpTook, 5*time.Second, "catalog dump must stay under 5s (schema-qualified pg_catalog queries)")

	want, err := Snapshot(headSnapshotTag(t))
	require.NoError(t, err)
	// 两个方向都断言：缺失 = I2 红；多出 = 有人改了迁移却没重跑快照生成。
	require.Empty(t, catalog.Missing(want, got), "I2: migrated catalog must be a superset of the head snapshot")
	require.Empty(t, catalog.Missing(got, want), "catalog must not grow beyond the committed head snapshot (regenerate it)")
	require.Equal(t, want.Static, got.Static)

	require.Empty(t, got.Dynamic.Violations, "dynamic partition rules must hold")
	require.Empty(t, got.Dynamic.Partitions, "migrations must not create partition instances")
	require.Empty(t, got.Violations, "migrations must not create views/triggers/policies/functions")
	require.Empty(t, catalog.UnexpectedExtensions(got, catalog.BaseExtensions))

	ledger, err := Status(ctx, db)
	require.NoError(t, err)
	require.Len(t, ledger.Applied, appliedMigrationCount(t, head))
	require.Empty(t, ledger.Pending)
	require.Empty(t, ledger.Mismatches)

	verdict, err := Verify(ctx, db)
	require.NoError(t, err)
	require.Equal(t, head, verdict.DBHead)
	require.Equal(t, int64(24), verdict.DBContract, "0025…0029 是 expand，最高的 contract 仍是 0024")
	require.Equal(t, verdict.BinaryContract, verdict.DBContract)
	require.Equal(t, head, verdict.BinaryHead, "二进制 head 从内嵌迁移集推导，不写死")
	require.True(t, verdict.Compatible(), strings.Join(verdict.Problems, "; "))
}

// TestHeadSnapshotMatchesUpToHead 是「head 快照 == 空库跑到 head 的形状」的**显式**
// 锚：tag 写死成当前 head 的 "0029"，而不是从 Head() 推导。0025、0028 均需要停机，不能直接 adopt。
//
// 0003 … 0028 快照是**历史冻结**（各自跑完时的 shape），不再随 head 重生成；它们的
// 可收养性由 adopt 用例 / down 链覆盖，head 比对只认 0029。0016 是纯数据迁移（金额
// 单位 ×10000），它的快照**与 0015 逐字节相同**——两个文件都必须在，缺一个说明快照
// 生成没跑全；而「相同」本身就是「0016 没混进 ALTER」的判据。
//
// 0012/0014 **没有独立快照**：0012 是纯 expand（加 labels 列 + shape CHECK + 回填）、
// 0014 是给 price_entries 加 1h 价列的纯 expand；0017…0020 同理（组织面四条未随任何
// 发布冻结的连续 expand）。它们的形状由更高版本的 head 快照反向覆盖，单独跑完时的形状在
// down 链里按运行期捕获比对
// （TestProbeContractDownRestoresShape / TestUpToHeadIsBaselineSupersetAndHeadRollsBack）。
func TestHeadSnapshotMatchesUpToHead(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	res, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	head, _ := Head()
	require.Equal(t, int64(29), head, "这条锚写死了 head 版本：加迁移时必须一起改它")
	require.Equal(t, head, res.To)

	got, err := Inspect(ctx, db)
	require.NoError(t, err)
	want, err := Snapshot("0029")
	require.NoError(t, err)
	require.Empty(t, catalog.Missing(want, got), "head 的 catalog 必须是 0029 快照的超集")
	require.Empty(t, catalog.Missing(got, want), "head 的 catalog 不得超出 0029 快照（重跑快照生成）")
	require.Equal(t, want.Static, got.Static, "0029 快照必须与空库跑到 head 的 Static 逐字节相等")
}

// T4：I3（expand-only）。同一条测试迁移写成 ADD COLUMN 必须通过，写成 DROP COLUMN
// 必须让 I3 红——否则「新 ⊇ 旧」是空话。
func TestExpandOnlyInvariant(t *testing.T) {
	ctx := context.Background()

	run := func(t *testing.T, second string) (catalog.Manifest, catalog.Manifest) {
		t.Helper()
		db := newEmptyDB(t)
		r := newRunner(db, probeFS(second), LockOptions{})
		_, err := r.up(ctx, UpOptions{Target: 1, AllowContract: true})
		require.NoError(t, err)
		before, err := catalog.Dump(ctx, db)
		require.NoError(t, err)
		_, err = r.up(ctx, UpOptions{AllowContract: true})
		require.NoError(t, err)
		after, err := catalog.Dump(ctx, db)
		require.NoError(t, err)
		require.NotEqual(t, before.Static, after.Static, "the second migration must change the catalog")
		return before, after
	}

	t.Run("expand passes", func(t *testing.T) {
		before, after := run(t, "ALTER TABLE public.probe_items ADD COLUMN experiment varchar NULL;\n")
		require.Empty(t, catalog.ExpandOnly(before, after))
	})

	t.Run("drop column fails I3", func(t *testing.T) {
		before, after := run(t, "ALTER TABLE public.probe_items DROP COLUMN note;\n")
		violations := catalog.ExpandOnly(before, after)
		require.NotEmpty(t, violations)
		require.Contains(t, strings.Join(violations, "\n"), "name=note")
	})

	t.Run("new unique index on existing table fails I3", func(t *testing.T) {
		before, after := run(t, "CREATE UNIQUE INDEX probe_items_note ON public.probe_items (note);\n")
		violations := catalog.ExpandOnly(before, after)
		require.NotEmpty(t, violations)
		require.Contains(t, strings.Join(violations, "\n"), "tightening")
	})
}

// 生成的 down 必须真能拆：up → 逐版本 down 到 0 → up 之后 catalog 逐字段相等
// （建表类迁移，spec §2.9 的「列集语义相等」在这里可以升格为逐字节相等）。
//
// down 只回滚**最后一个**版本，所以多版本时逐次回滚；0002 是索引类迁移，
// 它回滚后 0001 的表仍在，全部回滚完才允许断言「无残留表」。
func TestBaselineRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	before, err := Inspect(ctx, db)
	require.NoError(t, err)

	head, _ := Head()
	// down 是单步的且按版本倒序，断言的是「次数 = 已应用条数」。
	var summaries []string
	var rollDesc []int64
	for range appliedMigrationCount(t, head) {
		down, err := Down(ctx, db, DownOptions{AllowDestructive: true})
		require.NoError(t, err)
		require.Len(t, down.Rolled, 1, "down 是单步的")
		rollDesc = append(rollDesc, down.Rolled[0].Version)
		summaries = append(summaries, down.SQL[0])
	}
	// 版本号倒序（从迁移集推导，不逐值递减）比写死递减精确：一次 down 漏滚、跳滚
	// 或顺序反了都会红。
	all, err := loadMigrations(migrationFS)
	require.NoError(t, err)
	var wantDesc []int64
	for i := len(all) - 1; i >= 0; i-- {
		wantDesc = append(wantDesc, all[i].Version)
	}
	require.Equal(t, wantDesc, rollDesc, "回滚顺序必须是全部版本倒序")
	require.Contains(t, strings.Join(summaries, "\n"), "ROLLBACK DROPS:")

	var leftovers int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND c.relname <> $1`,
		catalog.ControlTable).Scan(&leftovers))
	require.Zero(t, leftovers, "down must drop every table it created")

	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	after, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, before.Static, after.Static, "round trip must converge to the same catalog")
}

// execScript 执行多语句 SQL 脚本（pgx 的无参 Exec 走 simple 协议，可一次多语句）。
func execScript(t *testing.T, db *sql.DB, script string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), script)
	require.NoError(t, err)
}

// T2：老路径（ent 自动迁移 + 五个 Ensure* + price_variants CHECK + codex-search seed）
// 建出来的库，与 0001 baseline 收敛到同一份静态指纹。
//
// **不 import internal/repository**：夹具是静态 SQL，直接 database/sql 执行——M0b 之后
// repository 会 import 本包，测试里 import 它会成环。
func TestLegacyBootstrapConvergesToBaseline(t *testing.T) {
	ctx := context.Background()
	fixture, err := os.ReadFile(filepath.Join("testdata", "legacy", LegacyFixture))
	require.NoError(t, err, "the legacy fixture must be committed (regenerate with gen -legacy before M0b)")
	require.NotContains(t, string(fixture), "\n\\restrict", "psql meta-commands must be stripped")

	db := newEmptyDB(t)
	execScript(t, db, string(fixture))

	legacy, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.NotEmpty(t, legacy.Static)
	require.Empty(t, legacy.Dynamic.Violations, "the legacy fixture carries day partitions; they must be valid instances")
	require.NotEmpty(t, legacy.Dynamic.Partitions, "the fixture must include day partitions (else the exclusion is untested)")

	adopted, err := Adopt(ctx, db, AdoptOptions{Snapshot: "0001", Tolerate: LegacyTolerances})
	require.NoError(t, err, "the legacy catalog must match the 0001 snapshot outside the documented allowlist")
	require.Len(t, adopted.Adopted, 1)
	require.Equal(t, OriginAdopted, adopted.Adopted[0].Origin)
	// 白名单必须是**活的**：老路径确实多造了 price_variants 的那条 CHECK，否则这条
	// 白名单就成了掩盖未来漂移的遮羞布。
	require.Len(t, adopted.Tolerated, 1, "exactly one known legacy delta (price_variants CHECK)")
	require.Contains(t, adopted.Tolerated[0], "price_variants_effect_at_least_one_v2")

	migrated, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, legacy.Static, migrated.Static, "A == B: up (here a no-op after adopt) must not drift the schema")

	golden, err := Snapshot("0001")
	require.NoError(t, err)
	for _, manifest := range []catalog.Manifest{legacy, migrated} {
		tolerated, diff := splitStaticDiff(golden, manifest, LegacyTolerances)
		require.Empty(t, diff, "outside the allowlist the legacy schema must equal the 0001 snapshot")
		require.Equal(t, adopted.Tolerated, tolerated, "the tolerated set must be exactly what Adopt reported")
	}
}

// R3-B：白名单按**整行**精确比较。把同名 CHECK 的定义改掉（名字一个字符都不变），
// Adopt 必须报 diff——前缀/正则式匹配会在这里把「错误定义」当成兼容基线放行。
func TestAdoptRejectsSameNameDifferentConstraintDef(t *testing.T) {
	ctx := context.Background()
	fixture, err := os.ReadFile(filepath.Join("testdata", "legacy", LegacyFixture))
	require.NoError(t, err)
	db := newEmptyDB(t)
	execScript(t, db, string(fixture))

	// 同名、不同 def：语义从「至少一个价格字段非空」缩成「只看 mult_bp」。
	execScript(t, db, `
ALTER TABLE public.price_variants DROP CONSTRAINT price_variants_effect_at_least_one_v2;
ALTER TABLE public.price_variants ADD CONSTRAINT price_variants_effect_at_least_one_v2 CHECK (mult_bp IS NOT NULL);
`)
	_, err = Adopt(ctx, db, AdoptOptions{Snapshot: "0001", Tolerate: LegacyTolerances})
	require.Error(t, err, "a same-name constraint with a different definition must not be tolerated")
	require.Contains(t, err.Error(), "does not match snapshot 0001")
	require.Contains(t, err.Error(),
		"unexpected: constraint|price_variants|name=price_variants_effect_at_least_one_v2|type=c|validated=true|def=CHECK (")
	require.Contains(t, err.Error(), "mult_bp IS NOT NULL")
	require.NotContains(t, err.Error(), "missing:", "the rejection must come from the extra (wrong) line, not from a lost baseline object")
}

// R2-1（PG 侧）：CRLF 检出的迁移照常执行，且换行差异不制造假 mismatch。
func TestCRLFMigrationExecutesAndDoesNotMismatch(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	const lf = "CREATE TABLE public.probe_crlf (\n\tid bigint NOT NULL,\n\tnote text NULL,\n\tPRIMARY KEY (id)\n);\n"
	crlf := strings.ReplaceAll(lf, "\n", "\r\n")

	crlfRunner := newRunner(db, oneUp("0001_probe.up.sql", crlf), LockOptions{})
	_, err := crlfRunner.up(ctx, UpOptions{})
	require.NoError(t, err)
	require.True(t, relationExists(t, db, "probe_crlf"), "a CRLF file must execute like its LF twin")
	require.Equal(t, 1, openCount(t, db, catalog.ControlTable))

	// 换行被 git/core.autocrlf 改写后重新检出（LF）⇒ 不算漂移：同一个 checksum。
	lfRunner := newRunner(db, oneUp("0001_probe.up.sql", lf), LockOptions{})
	_, err = lfRunner.up(ctx, UpOptions{})
	require.NoError(t, err, "CRLF vs LF must not be reported as a checksum mismatch")
	status, err := lfRunner.status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.Mismatches)
	require.Empty(t, status.Pending)
}

// T7：改一字节 ⇒ checksum mismatch（up 拒绝、status 报 mismatch）。
func TestChecksumMismatchIsFatal(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	const name = "migrations/0001_probe.up.sql"

	applied := newRunner(db, fstest.MapFS{
		name: &fstest.MapFile{Data: []byte("CREATE TABLE public.probe (id bigint PRIMARY KEY);\n")},
	}, LockOptions{})
	_, err := applied.up(ctx, UpOptions{})
	require.NoError(t, err)

	tamperedFS := fstest.MapFS{
		name: &fstest.MapFile{Data: []byte("CREATE TABLE public.probe (id bigint PRIMARY KEY, extra text NULL);\n")},
	}
	tampered := newRunner(db, tamperedFS, LockOptions{})
	_, err = tampered.up(ctx, UpOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "checksum mismatch")
	require.Contains(t, err.Error(), "0001_probe")

	status, err := tampered.status(ctx)
	require.NoError(t, err)
	require.Len(t, status.Mismatches, 1)
	require.Equal(t, int64(1), status.Mismatches[0].Version)
	require.NotEqual(t, status.Mismatches[0].Recorded, status.Mismatches[0].Current)

	// 表没被重建：账本与结构都没动。
	require.Equal(t, 1, openCount(t, db, catalog.ControlTable))
}

// T7 的严格版：对着真实的 0001 文件改**一个字节**，up 必须拒绝执行。
func TestChecksumMismatchOnRealBaselineOneByte(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)

	embedded, err := loadMigrations(migrationFS)
	require.NoError(t, err)
	tampered := make(fstest.MapFS, len(embedded))
	for _, m := range embedded {
		up := m.UpSQL
		if m.Version == 1 {
			up = strings.Replace(up, "SET search_path = public;", "SET search_path = public; ", 1)
			require.Len(t, up, len(m.UpSQL)+1, "tampering must add exactly one byte")
		}
		tampered[fmt.Sprintf("migrations/%04d_%s.up.sql", m.Version, m.Name)] = &fstest.MapFile{Data: []byte(up)}
	}
	_, err = newRunner(db, tampered, LockOptions{}).up(ctx, UpOptions{AllowContract: true})
	require.Error(t, err)
	require.Contains(t, err.Error(), "checksum mismatch")
	require.Contains(t, err.Error(), "immutable")
	// 拒绝发生在任何写入之前：账本仍是「升到 head 时写下的那几条」，一条不多。
	// 0001 基线 + 0002 身份组索引 + 0003 attempt_logs + 0004 request_patch +
	// 0005 accounts.failure_epoch + 0006 groups.service_tier_force + 0007 probe_rules +
	// 0008 probe_observer + 0009 group_price_overrides + 0010 probe_rule_threshold +
	// 0011 probe_legacy_contract + 0012 probe_rule_labels + 0013 probe_threshold_contract +
	// 0014 price_cache_ttl + 0015 usage_log_cache_ttl + 0016 money_unit_scale +
	// 0017 org_policy + 0018 usage_log_payer + 0019 org_funds + 0020 org_invites +
	// 0021 org_reports + 0022 wallet_active_grant_index + 0023 subscription_core +
	// 0024 subscription_contract + 0025 account_egress + 0026 stream_observation +
	// 0027 order_checkout_expiry + 0028 account_reentry + 0029 order_admin_actions；
	// 写死是有意的——这条断言同时钉住 head 的完整迁移集。
	require.Equal(t, versionRange(1, 29), appliedVersions(t, db))
}

// T7：Down 默认拒绝（必须显式 AllowDestructive），且拒绝信息里列出会丢什么。
func TestDownRequiresExplicitAllowDestructive(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	fsys := fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte("CREATE TABLE public.probe (id bigint PRIMARY KEY);\n")},
		"migrations/0001_probe.down.sql": &fstest.MapFile{Data: []byte(
			"-- ROLLBACK DROPS: probe 全部探针数据\nDROP TABLE IF EXISTS public.probe;\n")},
	}
	r := newRunner(db, fsys, LockOptions{})
	_, err := r.up(ctx, UpOptions{})
	require.NoError(t, err)

	_, err = r.down(ctx, DownOptions{})
	require.ErrorIs(t, err, ErrDestructiveDenied)
	require.Contains(t, err.Error(), "probe 全部探针数据", "the refusal must name what would be dropped")
	require.True(t, relationExists(t, db, "probe"), "a refused down must not touch the schema")

	res, err := r.down(ctx, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, res.Rolled, 1)
	require.Len(t, res.SQL, 1, "the CLI needs the exact SQL to print before it runs")
	require.False(t, relationExists(t, db, "probe"), "the table must be gone after a destructive down")
	require.Equal(t, 0, openCount(t, db, catalog.ControlTable))
}

// T7：origin='adopted' 的基线永久禁止 down；顺带跑通 Adopt 的三重校验。
func TestAdoptedBaselineCannotBeRolledBack(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	adoptable, tag := lastAdoptable(t)
	_, err := Up(ctx, db, UpOptions{Target: adoptable, AllowContract: true})
	require.NoError(t, err)

	// 抹掉账本 ⇒ 回到「有 schema、无账本」的存量库形态。
	_, err = db.ExecContext(ctx, `DROP TABLE public.`+catalog.ControlTable)
	require.NoError(t, err)
	adopted, err := Adopt(ctx, db, AdoptOptions{Snapshot: tag})
	require.NoError(t, err)
	require.Len(t, adopted.Adopted, migrationCountThrough(t, adoptable))
	require.Equal(t, OriginAdopted, adopted.Adopted[0].Origin)

	status, err := Status(ctx, db)
	require.NoError(t, err)
	require.Len(t, status.Applied, migrationCountThrough(t, adoptable))
	require.Equal(t, OriginAdopted, status.Applied[0].Origin)

	_, err = Down(ctx, db, DownOptions{AllowDestructive: true})
	require.ErrorIs(t, err, ErrAdoptedBaseline)

	// 账本本身还在（拒绝发生在任何 DDL 之前）。
	require.Equal(t, migrationCountThrough(t, adoptable), openCount(t, db, catalog.ControlTable))
}

// spec §2.8：账本空 + 已有 schema 时 up 必须拒绝并把运维指向 adopt（不自动收养）。
func TestUpRefusesExistingSchemaWithoutLedger(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	_, err := db.ExecContext(ctx, `CREATE TABLE public.legacy_payments (id bigint PRIMARY KEY)`)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.Error(t, err)
	msg := err.Error()
	require.Contains(t, msg, "1 business relations")
	// (1) 陈述「本二进制判断不了形状」，而不是替 adopt 下结论。
	require.Contains(t, msg, "cannot tell which schema shape", "文案必须承认自己判断不了库形状")
	// (2) adopt 必须以条件句出现（只在逐对象相符时可用）。
	require.Contains(t, msg, "-migrate adopt -snapshot <v>")
	require.Contains(t, msg, "object by object")
	require.NotContains(t, msg, "instead of up", "不得再把 adopt 陈述成 up 的替代动作")
	// (3) 必须点名回滚这一最常见成因。
	require.Contains(t, msg, "-migrate down")
	require.Contains(t, msg, "by hand")
	require.True(t, relationExists(t, db, "legacy_payments"), "a refused up must not touch the schema")
}

// TestDownReportsWatermarkBelowRequiredVersion 钉住 N1 的第二半：回滚把库降到
// RequiredVersion 之下时，DownResult 必须让调用方**无需重查库**就知道本二进制
// 随后会 readonly（进程活着、业务写面全拒）。
//
// 判据与 Decide 同向：这里用 Decide(Verdict{DBHead: res.Head}) 交叉验证，而不是把
// `head < RequiredVersion` 再抄一遍——两处判据一旦分叉（提水位时漏改一处），本用例
// 会红在交叉验证上，而不是继续打印一句错的安慰话。
func TestDownReportsWatermarkBelowRequiredVersion(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	// 造一个 head = RequiredVersion 的迁移集：回滚一步正好跌破水位。
	fsys := fstest.MapFS{}
	for v := int64(1); v <= RequiredVersion; v++ {
		fsys[fmt.Sprintf("migrations/%04d_probe.up.sql", v)] = &fstest.MapFile{Data: []byte(
			fmt.Sprintf("CREATE TABLE public.probe_%04d (id bigint PRIMARY KEY);\n", v))}
		fsys[fmt.Sprintf("migrations/%04d_probe.down.sql", v)] = &fstest.MapFile{Data: []byte(
			fmt.Sprintf("-- ROLLBACK DROPS: probe_%04d\nDROP TABLE IF EXISTS public.probe_%04d;\n", v, v))}
	}
	r := newRunner(db, fsys, LockOptions{})
	_, err := r.up(ctx, UpOptions{})
	require.NoError(t, err)

	res, err := r.down(ctx, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Equal(t, RequiredVersion-1, res.Head, "回滚一步后水位降一")
	require.True(t, res.NeedsReadonlyWarning(),
		"head %d < required %d ⇒ 本二进制随后会 readonly，必须当场告知", res.Head, RequiredVersion)
	require.Contains(t, res.ReadonlyReason(), fmt.Sprintf("head %d", res.Head))
	require.Contains(t, res.ReadonlyReason(), fmt.Sprintf("required version %d", RequiredVersion))

	// 交叉验证：同一枚水位喂给启动门必须得到 readonly。
	d := Decide(Verdict{DBHead: res.Head, BinaryHead: RequiredVersion})
	require.Equal(t, ModeReadonly, d.Mode,
		"DownResult 的 readonly 提示必须与启动门判定同向（两处判据不得分叉）")
}

// T8：两条连接验证 try-lock 语义（A 真 / B 假且错误带 classid/objid/等待时长）。
func TestAdvisoryLockIsTryLock(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	a, err := acquireLock(ctx, db, LockOptions{Timeout: 5 * time.Second})
	require.NoError(t, err)

	started := time.Now()
	_, err = acquireLock(ctx, db, LockOptions{Timeout: 150 * time.Millisecond, Poll: 10 * time.Millisecond})
	waited := time.Since(started)

	var busy *LockBusyError
	require.ErrorAs(t, err, &busy)
	require.Equal(t, lockClassID, busy.ClassID)
	require.Equal(t, lockObjID, busy.ObjectID)
	require.GreaterOrEqual(t, busy.Waited, 100*time.Millisecond)
	require.GreaterOrEqual(t, waited, 100*time.Millisecond)
	for _, want := range []string{"migration lock busy", "classid=", "objid=", "waited"} {
		require.Contains(t, err.Error(), want)
	}

	// A 释放后 B 能拿到——锁是会话级的，不是全局毒化。
	a.release(ctx)
	a = nil
	b, err := acquireLock(ctx, db, LockOptions{Timeout: 5 * time.Second})
	require.NoError(t, err)
	b.release(ctx)
}

// T8：并发 Up 的副作用只发生一次（探针表恰好 1 行、账本恰好 1 行）。
func TestConcurrentUpAppliesOnce(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	fsys := fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe (id bigint PRIMARY KEY);\nINSERT INTO public.probe VALUES (1);\n")},
	}
	const racers = 2
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := newRunner(db, fsys, LockOptions{Timeout: 30 * time.Second, Poll: 5 * time.Millisecond})
			_, err := r.up(ctx, UpOptions{})
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, 1, openCount(t, db, "probe"), "the migration body must run exactly once")
	require.Equal(t, 1, openCount(t, db, catalog.ControlTable))
}

// Down 的签名即闸门：ctx / db / opts，没有 steps。用**编译期**断言而不是反射：
// 多一个 steps 参数就编译不过（比运行时断言更强），也不需要运行测试。
var _ func(context.Context, *sql.DB, DownOptions) (DownResult, error) = Down

// R2：Down 只有一步——签名里没有 steps，且行为上一次只回滚最新版本。
func TestDownIsSingleStep(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	fsys := fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte("CREATE TABLE public.probe_one (id bigint PRIMARY KEY);\n")},
		"migrations/0001_probe.down.sql": &fstest.MapFile{Data: []byte(
			"-- ROLLBACK DROPS: probe_one\nDROP TABLE IF EXISTS public.probe_one;\n")},
		"migrations/0002_probe.up.sql": &fstest.MapFile{Data: []byte("CREATE TABLE public.probe_two (id bigint PRIMARY KEY);\n")},
		"migrations/0002_probe.down.sql": &fstest.MapFile{Data: []byte(
			"-- ROLLBACK DROPS: probe_two\nDROP TABLE IF EXISTS public.probe_two;\n")},
	}
	r := newRunner(db, fsys, LockOptions{})
	_, err := r.up(ctx, UpOptions{})
	require.NoError(t, err)

	res, err := r.down(ctx, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, res.Rolled, 1)
	require.Equal(t, int64(2), res.Rolled[0].Version, "the newest version is the one rolled back")
	require.False(t, relationExists(t, db, "probe_two"))
	require.True(t, relationExists(t, db, "probe_one"), "exactly one step: 0001 must still be applied")
	require.Equal(t, 1, openCount(t, db, catalog.ControlTable))

	// 再来一次回滚掉 0001；账本空了之后的 down 是 no-op，不是错误。
	require.Equal(t, int64(1), res.Head,
		"DownResult.Head 必须是回滚后剩下的最高版本（调用方靠它判断 readonly）")

	// 再来一次回滚掉 0001；账本空了之后的 down 是 no-op，不是错误。
	second, err := r.down(ctx, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Equal(t, int64(0), second.Head, "账本已空 ⇒ 水位 0")
	require.False(t, relationExists(t, db, "probe_one"))
	noop, err := r.down(ctx, DownOptions{AllowDestructive: true})
	require.NoError(t, err, "an empty ledger is a no-op, not an error")
	require.Equal(t, int64(0), noop.Head, "no-op 的水位仍是当前（空）账本")
	require.Equal(t, 0, openCount(t, db, catalog.ControlTable))
}

// R3-Tg：多版本 down 一次只回滚最新版本，顺序必须是 2 → 1。0002 的表 FK 依赖
// 0001：顺序反了会先 DROP 0001 而被依赖拒绝（红），不是「恰好能跑」。
func TestDownRollsBackNewestFirst(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	fsys := fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe_parent (id bigint PRIMARY KEY);\n")},
		"migrations/0001_probe.down.sql": &fstest.MapFile{Data: []byte(
			"-- ROLLBACK DROPS: probe_parent\nDROP TABLE IF EXISTS public.probe_parent;\n")},
		"migrations/0002_probe_child.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe_child (\n\tid bigint PRIMARY KEY,\n\tparent_id bigint NOT NULL REFERENCES public.probe_parent (id)\n);\n")},
		"migrations/0002_probe_child.down.sql": &fstest.MapFile{Data: []byte(
			"-- ROLLBACK DROPS: probe_child\nDROP TABLE IF EXISTS public.probe_child;\n")},
	}
	r := newRunner(db, fsys, LockOptions{})
	_, err := r.up(ctx, UpOptions{})
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2}, appliedVersions(t, db))

	first, err := r.down(ctx, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, first.Rolled, 1)
	require.Equal(t, int64(2), first.Rolled[0].Version, "the newest version goes first")
	require.False(t, relationExists(t, db, "probe_child"))
	require.True(t, relationExists(t, db, "probe_parent"))
	require.Equal(t, []int64{1}, appliedVersions(t, db))

	second, err := r.down(ctx, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, second.Rolled, 1)
	require.Equal(t, int64(1), second.Rolled[0].Version)
	require.False(t, relationExists(t, db, "probe_parent"))
	require.Empty(t, appliedVersions(t, db))
}

// R3-Ta：每条迁移一个事务（spec §2.1）。第二条迁移的 DDL 中途失败时：第一条的
// schema 与账本行**都在**；第二条既无 schema 残留、也无账本行——DDL 与记账同生共死。
// 把 apply 改成「整批一个事务」时，第一条会被连坐回滚，本用例必红。
func TestEachMigrationHasItsOwnTransaction(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	fsys := fstest.MapFS{
		"migrations/0001_probe.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe_first (id bigint PRIMARY KEY);\n")},
		"migrations/0002_probe_next.up.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE public.probe_second (id bigint PRIMARY KEY);\nSELECT 1 / 0;\n")},
	}
	_, err := newRunner(db, fsys, LockOptions{}).up(ctx, UpOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "0002_probe_next")

	require.True(t, relationExists(t, db, "probe_first"), "0001 must stay applied (per-migration transactions, not one batch)")
	require.False(t, relationExists(t, db, "probe_second"), "the failed 0002 must leave no schema behind")
	require.Equal(t, []int64{1}, appliedVersions(t, db), "the ledger must record exactly 0001")
}

// R3-Tb：DROP COLUMN 之后的库必须和「drop 之前的快照」逐行相等：dumper 不能把
// pg_attribute 的 dead row 当成 ghost 列（type=- / type=??? 之类畸形行），否则
// Adopt 会假拒一个健康库。
func TestDroppedColumnInvisibleToCatalog(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	adoptable, tag := lastAdoptable(t)
	_, err := Up(ctx, db, UpOptions{Target: adoptable, AllowContract: true})
	require.NoError(t, err)

	before, err := Inspect(ctx, db)
	require.NoError(t, err)
	golden, err := Snapshot(tag)
	require.NoError(t, err)
	require.Equal(t, golden.Static, before.Static, "sanity: a freshly migrated DB equals the adoptable snapshot")

	// 写入一行再删列：数据与 pg_attribute 的 dead row 都真实存在。
	execScript(t, db, `
INSERT INTO public.settings (key, type, value, updated_at) VALUES ('probe_dropped', 'string', 'x', now());
ALTER TABLE public.settings ADD COLUMN ghost text;
UPDATE public.settings SET ghost = 'gone' WHERE key = 'probe_dropped';
ALTER TABLE public.settings DROP COLUMN ghost;
`)

	after, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.NotContains(t, after.Static, "ghost", "a dropped column must not appear in the fingerprint")
	for _, line := range after.Lines() {
		require.NotContains(t, line, "type=-", "no malformed type for a dead attribute: %s", line)
		require.NotContains(t, line, "type=???", "no malformed type for a dead attribute: %s", line)
		require.NotContains(t, line, "pg.dropped", "no ghost attribute name: %s", line)
	}
	tolerated, diff := splitStaticDiff(before, after, nil)
	require.Empty(t, tolerated)
	require.Empty(t, diff, "DROP COLUMN must be invisible to the static fingerprint")

	// Adopt 视角：账本丢了之后，这个「曾经删过列」的库必须能收养成功。
	_, err = db.ExecContext(ctx, `DROP TABLE public.`+catalog.ControlTable)
	require.NoError(t, err)
	adopted, err := Adopt(ctx, db, AdoptOptions{Snapshot: tag})
	require.NoError(t, err, "a DB that once dropped a column must still be adoptable")
	require.Len(t, adopted.Adopted, migrationCountThrough(t, adoptable))
	require.Empty(t, adopted.Tolerated)
}

// R3-Td：只有分区父表（relkind='p'）的库也算「已有 schema」。它没有账本，不能被
// 当成空库继续跑 0001；必须拒绝并指向 adopt（而不是掉进 0001 的 CREATE TABLE 撞名）。
func TestUpRefusesPartitionParentWithoutLedger(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	execScript(t, db, `CREATE TABLE public.probe_parent (
	id bigint NOT NULL,
	created_at timestamptz NOT NULL
) PARTITION BY RANGE (created_at);`)

	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.Error(t, err)
	// 分区父表同样**只**陈述事实：adopt 是条件句，不是 up 的替代动作（见上一条用例）。
	require.Contains(t, err.Error(), "cannot tell which schema shape")
	require.Contains(t, err.Error(), "-migrate adopt -snapshot <v>")
	require.Contains(t, err.Error(), "1 business relations", "a partition parent must be counted as an existing business relation")
	require.True(t, relationExists(t, db, "probe_parent"), "the refusal must happen before 0001 touches the schema")
	require.False(t, relationExists(t, db, catalog.ControlTable), "a refused up must not write the ledger table")
}

// R3-D：contract 阶段默认拒跑。判断在**应用任何迁移之前**完成，一次性列出待应用
// 区间内的全部 contract 版本；不能先跑 expand 再在 contract 处失败（那会把库留在
// 半升级状态）。显式 AllowContract 才整批执行。
func TestUpRefusesContractWithoutOptIn(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	r := newRunner(db, contractFS(), LockOptions{})

	_, err := r.up(ctx, UpOptions{})
	require.Error(t, err)

	// 拒绝发生在任何写入之前：0001 的 expand DDL 没跑，连账本表都没建。
	require.False(t, relationExists(t, db, "probe_expand"), "no expand DDL may run before the contract gate")
	require.False(t, relationExists(t, db, "probe_pair"))
	require.False(t, relationExists(t, db, catalog.ControlTable), "a refused up must not write the ledger table")

	require.Contains(t, err.Error(), "2 contract migration(s)", "all blocked versions must be listed at once")
	require.Contains(t, err.Error(), "0002_cleanup_contract")
	require.Contains(t, err.Error(), "0003_drop_pair_contract")
	require.Contains(t, err.Error(), "irreversibly")
	require.Contains(t, err.Error(), "-allow-contract")

	// 显式承认后整批执行（含两条 contract）。
	res, err := r.up(ctx, UpOptions{AllowContract: true})
	require.NoError(t, err)
	require.Len(t, res.Applied, 3)
	require.Equal(t, int64(3), res.To)
	require.Equal(t, []int64{1, 2, 3}, appliedVersions(t, db))
	require.False(t, relationExists(t, db, "probe_expand"))
	require.False(t, relationExists(t, db, "probe_pair"))
}

// R3-D：闸门只覆盖**本次请求的区间**。Target=1 时 0002/0003 不在本次运行里，
// 不得拦住 0001 的 expand。
func TestUpContractGateCoversOnlyRequestedRange(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	r := newRunner(db, contractFS(), LockOptions{})

	res, err := r.up(ctx, UpOptions{Target: 1})
	require.NoError(t, err, "contracts beyond Target are not part of this run")
	require.Len(t, res.Applied, 1)
	require.Equal(t, []int64{1}, appliedVersions(t, db))
	require.True(t, relationExists(t, db, "probe_expand"))
}

// R3-D：已经 applied 的 contract 不再拦（blocked 只算「待应用区间」里的版本）。
func TestUpContractGateSkipsAlreadyApplied(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	r := newRunner(db, contractFS(), LockOptions{})

	_, err := r.up(ctx, UpOptions{Target: 2, AllowContract: true})
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2}, appliedVersions(t, db))

	_, err = r.up(ctx, UpOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "0003_drop_pair_contract")
	require.NotContains(t, err.Error(), "0002_cleanup_contract", "an applied contract must not be reported as blocked")
	require.Equal(t, []int64{1, 2}, appliedVersions(t, db), "a refused up must not change the ledger")
}

// R3-Te-a：DB 里多出快照没有的表 ⇒ Adopt 必须报 diff（不是只查缺失）。
func TestAdoptRejectsUnexpectedTable(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	// 收养对象是 0001 快照：库必须恰好是 0001 的形状（0002 的对象会先被报成
	// unexpected，真正要测的 rogue_table 就被淹没了）。
	_, err := Up(ctx, db, UpOptions{Target: 1})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DROP TABLE public.`+catalog.ControlTable)
	require.NoError(t, err)
	execScript(t, db, `CREATE TABLE public.rogue_table (id bigint PRIMARY KEY);`)

	_, err = Adopt(ctx, db, AdoptOptions{Snapshot: "0001"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match snapshot 0001")
	require.Contains(t, err.Error(), "unexpected: table|rogue_table|")
}

// R3-Te-b：快照里有、库里没有 ⇒ 仍是 diff，白名单也不能覆盖（缺失方向）。
func TestAdoptRejectsMissingBaselineTable(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{Target: 1})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DROP TABLE public.`+catalog.ControlTable)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DROP TABLE public.stats_agg_watermark`)
	require.NoError(t, err)

	_, err = Adopt(ctx, db, AdoptOptions{Snapshot: "0001", Tolerate: LegacyTolerances})
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match snapshot 0001")
	require.Contains(t, err.Error(), "missing: table|stats_agg_watermark|")
}

// TestAdoptRefusesZeroInstanceDataMigration：**形状相同 ≠ 数据已缩放**。
//
// 0016 是纯数据迁移（每个金额列 ×10000），catalog 指纹与 0015 **逐字节相同** ⇒ 收养
// 的「①逐对象相等」判据对它完全失效。收养到 0016 会把账本记成已应用、数据仍是旧单位，
// 之后每一次读都是 1/10000 的静默错账（且没有任何后续信号会提示）。
//
// 判据必须是「目标版本在 needsZeroInstances 里 ⇒ 拒绝」，且拒绝发生在**任何写入之前**：
// 账本必须一行都没有（否则运维会以为收养成功一半）。
func TestAdoptRefusesZeroInstanceDataMigration(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	// 走到 0015 的形状（0016 的前一版），账本清空以模拟「已有库、账本丢失」。
	_, err := Up(ctx, db, UpOptions{Target: 15, AllowContract: true})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DROP TABLE public.`+catalog.ControlTable)
	require.NoError(t, err)

	for _, z := range NeedsZeroInstances() {
		tag := fmt.Sprintf("%04d", z)
		_, err = Adopt(ctx, db, AdoptOptions{Snapshot: tag})
		require.Error(t, err, "收养 %s 必须被拒：不可绕过停机闸门", tag)
		require.Contains(t, err.Error(), "requires zero instances")
		require.Contains(t, err.Error(), fmt.Sprintf("adopt %04d first", z-1))
		if z != 16 {
			require.NotContains(t, err.Error(), "old unit")
		}
	}
	// 0029 可收养（TestAdoptedBaselineCannotBeRolledBack 跑通正向路径），0025、0028 仍必须拒绝。
	_, tag := lastAdoptable(t)
	require.Equal(t, "0029", tag)

	// 拒绝发生在写入之前：账本仍不存在（或为空），数据一个字节都没动。
	_, err = db.ExecContext(ctx, `SELECT count(*) FROM public.`+catalog.ControlTable)
	require.Error(t, err, "拒绝路径不得创建账本行")
	require.Contains(t, err.Error(), "does not exist")
}

// TestAdoptThenUpScalesMoneyUnitPG 钉住 adopt 守卫**替代路径**的完整正向链路：
// 账本丢了 + 数据仍是旧单位时，运维必须能做到「adopt 0015 → `-migrate up`」，
// 并且缩放真的跑一遍。这条是 `TestAdoptRefusesZeroInstanceDataMigration` 的对偶：
// 守卫只会**拒绝** 0016，若不覆盖这条正向路径，守卫就可能退化成「谁都收养不了」。
//
// 库必须**只由迁移建出来**（`CloneEmpty` + `Up`），不能用 `pgtest.Clone` 的模板库：
// 模板库的 bootstrap 会补上与快照不同名的约束（实测 `price_variants_effect_at_least_one_v2`
// 被判成 unexpected），那是「存量库走 ent/bootstrap」的形状，adopt 本来就该拒它。
// 也因此这里只种**非分区**表（users/price_entries/settings）：空库上没有日分区。
func TestAdoptThenUpScalesMoneyUnitPG(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	// 0015 形状（0016 的前一版），数据仍是旧单位。
	_, err := Up(ctx, db, UpOptions{Target: 15, AllowContract: true})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
INSERT INTO public.users (email, password_hash, balance, balance_warning_threshold, created_at, updated_at)
VALUES ('adopt-scale@example.com', 'x', 1, 500, now(), now());
INSERT INTO public.price_entries (model, mode, input_per_m, output_per_m, cache_read_per_m,
                                  cache_write_per_m, cache_write_1h_per_m, created_at, updated_at)
VALUES ('adopt-scale-model', 'token', 600, NULL, 0, NULL, 123, now(), now());
INSERT INTO public.settings (key, type, value, updated_at) VALUES
        ('default_user_temp_balance', 'number', '7', now());
`)
	require.NoError(t, err)

	// 账本丢失（存量库的形态）：schema 在、账本不在。
	_, err = db.ExecContext(ctx, `DROP TABLE public.schema_migrations`)
	require.NoError(t, err)

	// 这一条钉的是「adopt 0015 → up」这条**特定**路径，所以 tag 写死 0015 而不是
	// lastAdoptable(t)：本用例的语义是「停在 0015 的旧单位库」。0015 在清单前一版，收养它
	// 必须成功（这是 0016 唯一被允许的前置路径）。
	tag := "0015"
	adopted, err := Adopt(ctx, db, AdoptOptions{Snapshot: tag})
	require.NoError(t, err, "adopt %s 必须成功（这是 0016 唯一被允许的前置路径）", tag)
	adoptable, err := strconv.ParseInt(tag, 10, 64)
	require.NoError(t, err)
	require.Len(t, adopted.Adopted, migrationCountThrough(t, adoptable), "0015 及之前的每一条迁移都被收养")

	// 收养本身**不缩放**数据：负向锚，防止把「adopt 顺手跑数据」当成结论。
	requireInt(t, db, `SELECT balance FROM public.users WHERE email = 'adopt-scale@example.com'`, 1,
		"adopt 只记账，不动数据")

	res, err := Up(ctx, db, UpOptions{Target: 16})
	require.NoError(t, err, "adopt 0015 之后 up 必须能跑到 16")
	require.Equal(t, int64(16), res.To)
	require.Len(t, res.Applied, 1, "只缺 0016 一条")
	require.Equal(t, int64(16), res.Applied[0].Version)

	requireInt(t, db, `SELECT balance FROM public.users WHERE email = 'adopt-scale@example.com'`, 10_000,
		"adopt 之后 up 必须真的把 users.balance ×10000")
	requireInt(t, db, `SELECT input_per_m FROM public.price_entries WHERE model = 'adopt-scale-model'`, 6_000_000,
		"价表同一条事务里一起缩放")
	var temp string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT value FROM public.settings WHERE key = 'default_user_temp_balance'`).Scan(&temp))
	require.Equal(t, "70000", temp, "settings 的整数串金额键同样 ×10000")

	// 账本终态：16 条、head=16（不是 adopted-only 的悬空状态）。
	var applied, maxVersion int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*), max(version) FROM public.schema_migrations`).Scan(&applied, &maxVersion))
	require.Equal(t, int64(16), maxVersion, "账本 head 必须到 16")
	require.Equal(t, int64(adoptable)+1, applied, "收养 %d 条 + 0016 一条", adoptable)
}

// requireInt 读一列 int64 并断言（本文件的小工具，避免再引一层 helper）。
func requireInt(t *testing.T, db *sql.DB, query string, want int64, label string) {
	t.Helper()
	var got int64
	require.NoError(t, db.QueryRowContext(context.Background(), query).Scan(&got), label)
	require.Equal(t, want, got, "%s", label)
}

// R3-Tf：账本空但 settings.schema_version 有值 ⇒ 判定「账本丢失」并拒绝，不能把
// 一个有版本记录的库静默收养成基线。
func TestAdoptRejectsLedgerLostSchemaVersion(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	adoptable, tag := lastAdoptable(t)
	_, err := Up(ctx, db, UpOptions{Target: adoptable, AllowContract: true})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DROP TABLE public.`+catalog.ControlTable)
	require.NoError(t, err)
	execScript(t, db, `INSERT INTO public.settings (key, type, value, updated_at)
VALUES ('schema_version', 'string', '1', now());`)

	// 必须用可收养的 tag 才能走到「账本丢失」判据，否则停机守卫会提前拒绝。
	_, err = Adopt(ctx, db, AdoptOptions{Snapshot: tag})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ledger lost")
	require.Contains(t, err.Error(), `schema_version="1"`)
}

// TestUp0002PreservesExistingCodexRows 是 0002 的**存量库升级**证据：先升到
// 0001 并写入一对 Codex 账号（旧两列唯一索引只允许一行），此时同键 BPS 行必须
// 被拒；升到 head 之后同一 BPS 行必须能插入，且 Codex 行原样不动。这条直接覆盖
// 线上「已有 codex-oauth、再登 BPS」的升级路径。
func TestUp0002PreservesExistingCodexRows(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	_, err := Up(ctx, db, UpOptions{Target: 1})
	require.NoError(t, err)

	execScript(t, db, `
INSERT INTO public.templates (name, base_url, credential_type, supported_formats, models, format_models, model_mapping, updated_at, created_at)
VALUES ('legacy-tpl', '', 'codex-oauth', '["openai-responses"]'::jsonb, '[]'::jsonb, '{}'::jsonb, '{}'::jsonb, now(), now());
INSERT INTO public.accounts (name, upstream_key, updated_at, created_at, template_id)
VALUES ('legacy-codex', '', now(), now(), 1),
       ('legacy-bps', '', now(), now(), 1);
INSERT INTO public.account_exts (account_id, credential_type, codex_email, codex_account_id, codex_oauth_token, codex_oauth_refresh_token, codex_identity)
VALUES (1, 'codex-oauth', 'same@example.com', 'acct-1', 'at-codex', 'rt-codex', '{"installation_id":"i-1"}'::jsonb);
`)

	// 0001 形态：同键 BPS 行必须被两列唯一索引拒绝（这就是线上 bug 的 DB 面）。
	_, err = db.ExecContext(ctx, `
INSERT INTO public.account_exts (account_id, credential_type, codex_email, codex_account_id, codex_oauth_token)
VALUES (2, 'bps', 'same@example.com', 'acct-1', 'at-bps');
`)
	require.Error(t, err, "0001 的两列唯一索引必须挡住同一身份的 BPS 行")

	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `
INSERT INTO public.account_exts (account_id, credential_type, codex_email, codex_account_id, codex_oauth_token)
VALUES (2, 'bps', 'same@example.com', 'acct-1', 'at-bps');
`)
	require.NoError(t, err, "0002 之后同一身份的 BPS 行必须可插入")

	var codexToken, bpsToken string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT codex_oauth_token FROM public.account_exts WHERE account_id = 1`).Scan(&codexToken))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT codex_oauth_token FROM public.account_exts WHERE account_id = 2`).Scan(&bpsToken))
	require.Equal(t, "at-codex", codexToken, "升级不得改写既有 Codex 凭据")
	require.Equal(t, "at-bps", bpsToken)
}

// TestDown0002FailsLoudlyWhenIdentitiesCoexist 0002 的 down 在**合法并存状态**下
// 无法恢复两列全表唯一索引（Codex + BPS 同身份两行）。它必须：
//   - 失败，且原因说清「这是合法并存，不是脏数据」；
//   - 整体回滚（库仍停在 0002），两行都还在——绝不为了能回滚顺手删行。
//
// down 是单步的：先逐次回滚到 0002，才轮到 0002 的 down 面对「两行并存」这个合法状态。
func TestDown0002FailsLoudlyWhenIdentitiesCoexist(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)

	for _, want := range []int64{29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4} {
		rolled, err := Down(ctx, db, DownOptions{AllowDestructive: true})
		require.NoErrorf(t, err, "%04d 的 down 与本用例无关，必须先成功", want)
		require.Len(t, rolled.Rolled, 1)
		require.Equal(t, want, rolled.Rolled[0].Version, "按版本倒序回滚")
	}

	rolled3, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err, "0003 的 down 与本用例无关，必须先成功")
	require.Len(t, rolled3.Rolled, 1)
	require.Equal(t, attemptLogMigrationVersion, rolled3.Rolled[0].Version)

	execScript(t, db, `
INSERT INTO public.templates (name, base_url, credential_type, supported_formats, models, format_models, model_mapping, updated_at, created_at)
VALUES ('coexist-tpl', '', 'codex-oauth', '["openai-responses"]'::jsonb, '[]'::jsonb, '{}'::jsonb, '{}'::jsonb, now(), now());
INSERT INTO public.accounts (name, upstream_key, updated_at, created_at, template_id)
VALUES ('coexist-codex', '', now(), now(), 1),
       ('coexist-bps', '', now(), now(), 1);
INSERT INTO public.account_exts (account_id, credential_type, codex_email, codex_account_id, codex_oauth_token)
VALUES (1, 'codex-oauth', 'both@example.com', 'acct-both', 'at-codex'),
       (2, 'bps', 'both@example.com', 'acct-both', 'at-bps');
`)

	_, err = Down(ctx, db, DownOptions{AllowDestructive: true})
	require.Error(t, err, "并存状态下不能静默回滚")
	require.Contains(t, err.Error(), "keep one account per identity",
		"拒绝必须说明这是合法并存，而不是把 23505 直接甩给运维")

	head, _ := Head()
	status, err := Status(ctx, db)
	require.NoError(t, err)
	// 已回滚掉的是 0002 之上的全部版本，数目从迁移集推，不能用 int(head)-2（版本号未必连续）。
	rolledAbove0002 := appliedMigrationCount(t, head) - 2 // 0001/0002 仍已应用
	require.Len(t, status.Applied, 2,
		"失败的 down 必须整体回滚：库停在 0002（0002 之上的全部版本已在上面回滚）")
	require.Len(t, status.Pending, rolledAbove0002, "0002 之上的全部版本已回滚 ⇒ 重新待应用")
	require.Equal(t, attemptLogMigrationVersion, status.Pending[0].Version)
	require.Equal(t, int64(4), status.Pending[1].Version)
	require.Equal(t, int64(5), status.Pending[2].Version)
	require.Equal(t, int64(6), status.Pending[3].Version)
	require.Equal(t, int64(7), status.Pending[4].Version)
	require.Equal(t, int64(8), status.Pending[5].Version)
	require.Equal(t, int64(9), status.Pending[6].Version)
	require.Equal(t, int64(10), status.Pending[7].Version)
	require.Equal(t, int64(11), status.Pending[8].Version)
	require.Equal(t, int64(12), status.Pending[9].Version)
	require.Equal(t, int64(13), status.Pending[10].Version)
	require.Equal(t, int64(14), status.Pending[11].Version)
	require.Equal(t, int64(15), status.Pending[12].Version)
	require.Equal(t, int64(16), status.Pending[13].Version)
	require.Equal(t, int64(17), status.Pending[14].Version)
	require.Equal(t, int64(18), status.Pending[15].Version)
	require.Equal(t, int64(19), status.Pending[16].Version)
	require.Equal(t, int64(20), status.Pending[17].Version)
	require.Equal(t, int64(21), status.Pending[18].Version)
	require.Equal(t, int64(22), status.Pending[19].Version)
	require.Equal(t, int64(23), status.Pending[20].Version)
	require.Equal(t, int64(24), status.Pending[21].Version)
	require.Equal(t, int64(25), status.Pending[22].Version)
	require.Equal(t, int64(26), status.Pending[23].Version)
	require.Equal(t, int64(27), status.Pending[24].Version)
	require.Equal(t, int64(28), status.Pending[25].Version)
	require.Equal(t, int64(29), status.Pending[26].Version)

	var rows int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM public.account_exts WHERE codex_email = 'both@example.com'`).Scan(&rows))
	require.Equal(t, 2, rows, "拒绝回滚不得删掉任何一行")
}

// head（0029）的正反面证据（S2a + 后续 expand + 本树**三条** contract）：
//
//	正面（expand 段 0003..0010）：升到 Target=10 ⇒ I2（catalog ⊇ **0002** 快照）+
//	      I3（0003..0010 相对 0002 只加不删）、0003 的 attempt_logs 父表与
//	      err_logs.attempt_ordinal 在、0004 的 template_exts.request_patch 在且可空、
//	      0005 的 accounts.failure_epoch 在、0006 的 groups.service_tier_force 在且可空、
//	      0007 的 probe_rules/probe_rule_state 两表在、0008 的三维选择器/语义参数列与
//	      account_conditions 表在、0009 的 group_price_overrides/group_price_override_rules
//	      两表在、0010 的 degraded_threshold 列（默认 3 + 双向 CHECK）在、版本门放行；
//	正面（0011 contract + 0012 expand）：再升一步到 **Target=12**（必须显式
//	      AllowContract，0011 是 contract）⇒ 0011 只删不加（outcome/reason/group_id +
//	      旧部分索引）、0012 只加不删（labels jsonb + shape CHECK + 种子回填），
//	      库停在 12；这一段的形状 on the fly 捕获成 **atExpand12**（0013 的 down 唯一
//	      可比的锚，事后无法从任何快照重建——0012 没有独立快照）。
//	正面（contract 段 0013）：再升一步（显式 AllowContract）⇒ 0001..0013 全部应用，
//	      库停在 13，catalog 与 **0013 快照逐字节相等**。contract 段**不进** ExpandOnly：
//	      它按定义就是收缩（0013 删 degraded_threshold 与它的双向 CHECK）；这一段的形状
//	      on the fly 捕获成 **atHead13**（0014 的 down 唯一可比的锚）。
//	正面（contract 之后的 expand 段 0014…0023）：升 Target=14 ⇒ 0014 只给 price_entries
//	      加 1h 价列，形状捕获成 **at0014**（0015 的 down 唯一可比的锚）；再升 Target=15
//	      ⇒ **at0015**，0015 只给 usage_logs 表尾加两列 1h 缓存写事实，catalog 与
//	      **0015 快照逐字节相等**（0016 的 down 唯一可比的锚）；再升 Target=16 ⇒ 0016 是
//	      **纯数据**迁移（金额单位 ×10000，无任何 DDL）⇒ catalog 必须与 at0015 **逐字节
//	      相同**、并与 **0016 快照**（= 0015 快照）相等（0017 的 down 锚）；再升 Target=17
//	      ⇒ 0017 只建组织政策轴三表 + 两个部分唯一索引，形状捕获成 **at0017**（0018 的
//	      down 锚）；再升 Target=18 ⇒ 0018 只给 usage_logs 表尾追加两列 + 一条 NOT VALID
//	      CHECK，形状捕获成 **at0018**（0019 的 down 锚）；再升 Target=19 ⇒ 0019 只建组织
//	      资金面两表 / 成员四列 / 组织车道部分索引，**且** 0018 的
//	      usage_logs_payer_check 在此被 VALIDATE（catalog 指纹的 `validated=` 位从 false
//	      变 true）——形状捕获成 **at0019**（0020 的 down 锚）；再升 Target=20 ⇒ 0020 只建
//	      组织邀请 org_invites + 组织审计 org_audit_log 两表与三个索引，形状捕获成
//	      **at0020**（0021 的 down 锚）；再升 Target=21 ⇒ 0021 建 usage_org_group_hourly
//	      组织×分组×小时桶**分区父表**（PARTITION BY RANGE (bucket_time)，具体日分区由
//	      EnsureAllTablePartitions 预建、迁移不让分区实例出现）+ org_balance_logs/
//	      org_audit_log 的两个 (org_id) 索引，形状捕获成 **at0021**（0022 的 down 锚）；
//	      再升 Target=22 ⇒ 0022 只加 temp_balances 的**未过期正额部分索引**
//	      tempbalance_active_grant = (user_id) INCLUDE (expires_at, amount)
//	      WHERE amount > 0（非唯一、纯加对象），形状捕获成 **at0022**（0023 的 down 锚），
//	      catalog 与 **0022 快照逐字节相等**；再升 Target=23 ⇒ 0023（订阅制四表
//	      subscription_plans / subscriptions / subscription_cycles / subscription_events
//	      + orders 的 kind/subscription_id/cycle_index/segment 四列与其 CHECK/FK/索引），
//	      形状捕获成 **at0023**（0024 的 down 锚），catalog 与 **0023 快照逐字节相等**。
//	      十段各自「只加不删」（catalog.Missing 双向 + ExpandOnly）。
//	正面（contract 段 0024，**本树第三条 contract**）：再升一步（显式 AllowContract）⇒
//	      head=24，外键 `temp_balances → users` 的动作改成 ON DELETE CASCADE，`orders` 上
//	      多出两条部分唯一（orders_one_pending_subscription_per_user /
//	      orders_one_pending_segment）与一条部分索引 orders_subscription_slot；
//	      catalog 与 **0024 快照逐字节相等**。contract 段**不进** ExpandOnly：它按定义
//	      就是收紧（既有表的 UNIQUE + 既有外键的动作改写）——判据换成
//	      「新对象确实加了」+「旧外键定义那一行确实被替换」。
//	正面（0025，expand）：账号出口尾项与 BPS 凭据代际，catalog 与 0025 快照逐字节相等。
//	正面（0026，expand）：err_logs 只增三列。
//	正面（0027，expand）：订单只新增收银台截止时间，catalog 与 0027 快照逐字节相等。
//	正面（0028，expand）：删除时额度证明、集合水位与活号索引，catalog 与 0028 快照逐字节相等。
//	正面（0029，expand）：只新增人工订单凭证表及其约束与索引，catalog 与 0029 快照逐字节相等。
//	反面：down 五步逐次回到 0028、0027、0026、0025、0024；再回滚 0024 = 三条索引消失、外键动作回到
//	      NO ACTION、catalog **逐字节**回到 **at0023**；再 down 一步回滚 0023 = 订阅四表与
//	      orders 四列消失、catalog **逐字节**回到 **at0022**；再 down 一步回滚 0022 = temp_balances
//	      部分索引消失、catalog **逐字节**回到 **at0021**；再 down 一步回滚 0021 = 组织**小时桶分区
//	      父表** + 两个索引消失、**逐字节**回到 **at0020**；再 down 一步回滚 0020 = 组织邀请/审计
//	      两表消失、**逐字节**回到 **at0019**；再 down 一步回滚 0019 = 组织资金面两表/
//	      四列/索引消失，catalog 与 **at0018** 在**剥掉 validated= 位之后**按行集合相等
//	      （VALIDATE 没有逆操作：down 不改回 NOT VALID，见 0019 down 文件头）；再 down
//	      一步回滚 0018 = 付款主体两列与 usage_logs_payer_check 消失、catalog **逐字节**
//	      回到 **at0017**（down 只 DROP COLUMN、不重建列 ⇒ 剩余对象 attnum 不漂移）；
//	      再 down 一步回滚 0017 = 组织三表与它们的索引/约束/序列消失、**逐字节**回到
//	      **at0016**；再 down 一步回滚 0016 = 数据回到旧单位、catalog **逐字节不变**
//	      （纯数据迁移的判据）；再 down 一步回滚 0015 = usage_logs 两列消失、
//	      **逐字节**回到 at0014；再 down 一步回滚 0014 = price_entries 1h 价列消失、
//	      逐字节回到 atHead13（= 0013 快照）；再 down 一步回滚 0013 = 阈值列与双向
//	      CHECK 回来、catalog 与 **atExpand12 归一化后按行集合相等**（ADD COLUMN 只能
//	      追加，attnum 必然漂移——所以这里剥 `|attnum=N`，**不**逐字节比 Static）；
//	      再 down 一步回滚 0012 = labels 列与它的 shape CHECK 消失、与 **0011 冻结快照**
//	      同样**归一化**后相等；再 down 一步回滚 0011 = 三列与旧部分索引回来、与本次升级
//	      中途捕获的 **atExpand10 归一化**后相等；再 down 一步回滚 0010 =
//	      degraded_threshold 消失、与 0009 冻结快照同样**归一化**后相等；再逐步 down
//	      0009 / 0008 = 与 0008 / 0007 冻结快照各同样**归一化**后相等——因为 down 0013
//	      把 degraded_threshold、down 0011 把 group_id/outcome/reason 重加在**表尾**，
//	      这个 attnum 漂移会一路带到 0008/0007，六步（0013→0012→0011→0010→0009→0008
//	      的回滚）因此**只能**按行集合比；0007 及更早**恢复逐字节断言**（那些迁移只删
//	      尾部对象、attnum 不变），5 步与 5 组对象一一对应（按各自 down 文件核对）：
//	        down 0007 ⇒ probe_rule_state / probe_rules 两表消失
//	        down 0006 ⇒ groups.service_tier_force 消失
//	        down 0005 ⇒ accounts.failure_epoch 消失
//	        down 0004 ⇒ template_exts.request_patch 消失
//	        down 0003 ⇒ attempt_logs 表与其序列、err_logs.attempt_ordinal 消失
//	      每步的 catalog **逐字节**回到 0006/0005/0004/0003/0002 快照——down 文件
//	      真的能拆干净。前面两个归一化步的对象同样按 down 文件：down 0009 ⇒
//	      group_price_overrides / group_price_override_rules 两表；down 0008 ⇒
//	      account_conditions 表 + probe 两表的事实列与约束。
//	      （归一化比较 = 0010/0009/0008/0007 四步；逐字节比较 = 0006 及以下。）
//
// 为什么 before 是 0002 而不是 0001：用户那条 0002（身份组部分唯一索引）是「拆
// 索引」——它不是只加不删，拿 0001 当 before 会让 ExpandOnly 断言变成在考别人的
// 迁移。这里只证明「后续这些 expand 迁移」是纯 expand。
//
// 为什么必须分段升（10 → 12 → 13 → 14 → 15 → 16 → 17 → 18 → 19 → 20 → 21 → 22 → 23 → 24 → 25 → 26 → 27 → 28 → 29）：
// 0011/0013/0024 是 contract，默认 `UpOptions` 会整批拒绝
// （`TestUpRefusesContractWithoutOptIn`）；而
// atExpand10 是 0011 的 down 唯一可比的锚、atExpand12 是 0013 的 down 的锚、atHead13 是
// 0014 的 down 的锚、at0014 是 0015 的 down 的锚、at0015 是 0016 的 down 的锚（纯数据 ⇒
// 前后形状相同，这条锚证明「形状没变」本身就是 0016 的判据）、at0016 是 0017 的 down 的
// 锚、at0017 是 0018 的 down 的锚、at0018 是 0019 的 down 的锚（VALIDATE 不可逆，见
// 0019）、at0019 是 0020 的 down 的锚、at0020 是 0021 的 down 的锚、at0021 是 0022 的
// down 的锚、at0022 是 0023 的 down 的锚、at0023 是 0024 的 down 的锚——这些中间形状都
// 只能在这一刻捕获，事后无法从任何快照重建（0010/0012/0014 没有独立快照，0017…0020
// 也**不**生成中间快照文件，0013/0014 的 attnum 布局在新库上不可复现；0021/0022/0023
// 虽留有历史 head 快照 0021.catalog.txt / 0022.catalog.txt / 0023.catalog.txt，
// 0022/0023/0024 的 down 仍按运行期捕获的 at0021 / at0022 / at0023 逐字节比对）。
//
// 最后一条尤其重要：down 漏一个对象（比如忘了序列）在下一次 up 时会以
// "already exists" 的形式炸在别人的迁移里，而不是炸在这里。
func TestUpToHeadIsBaselineSupersetAndHeadRollsBack(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	head, _ := Head()
	require.Equal(t, int64(29), head, "这条锚写死了 head 版本：加迁移时必须一起改它")

	// —— expand 段（第一段）：只跑 0001..0010，把 0011（contract）留到下一段显式确认 ——
	expandRes, err := Up(ctx, db, UpOptions{Target: 10})
	require.NoError(t, err)
	require.Equal(t, int64(10), expandRes.To)
	require.Equal(t, versionRange(1, 10), appliedVersions(t, db), "0001..0010 每条迁移都真的被应用")

	atExpand10, err := Inspect(ctx, db)
	require.NoError(t, err)
	base, err := Snapshot("0002")
	require.NoError(t, err)
	require.Empty(t, catalog.Missing(base, atExpand10), "I2: expand head 的 catalog 必须是 0002 快照的超集")
	added := catalog.Missing(atExpand10, base)
	require.NotEmpty(t, added, "0003..0010 必须真的改变 catalog（否则本用例是空话）")
	t.Logf("0003..0010 add %d catalog objects (attempt_logs table/columns/indexes/sequence + err_logs column + template_exts column + accounts column + groups column + probe_rules/probe_rule_state tables + 0008 selector/fact columns + account_conditions table + 0009 group_price_overrides/group_price_override_rules tables + 0010 degraded_threshold column/CHECK)", len(added))
	require.Empty(t, catalog.ExpandOnly(base, atExpand10), "I3: 0003..0010 只能加对象，不能删/改类型/加 UNIQUE")

	// 0003 的既有证据（父表 + 可空列）。
	require.True(t, relationExists(t, db, "attempt_logs"), "0003 必须建 attempt_logs 父表")
	var nullable bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT is_nullable = 'YES' FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'err_logs' AND column_name = 'attempt_ordinal'`).
		Scan(&nullable))
	require.True(t, nullable, "err_logs.attempt_ordinal 必须可空（循环不可见的行没有序号）")

	// 0004 的正面证据：request_patch 列真实存在、jsonb、可空（NULL = 未配置）。
	var patchType, patchNullable string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT data_type, is_nullable FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'template_exts' AND column_name = 'request_patch'`).
		Scan(&patchType, &patchNullable))
	require.Equal(t, "jsonb", patchType, "0004 必须把 request_patch 加成 jsonb 列")
	require.Equal(t, "YES", patchNullable, "NULL = 未配置，列必须可空")

	// 0006 的正面证据：service_tier_force 列真实存在、jsonb、可空（NULL = 无配置）。
	var forceType, forceNullable string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT data_type, is_nullable FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'groups' AND column_name = 'service_tier_force'`).
		Scan(&forceType, &forceNullable))
	require.Equal(t, "jsonb", forceType, "0006 必须把 groups.service_tier_force 加成 jsonb 列")
	require.Equal(t, "YES", forceNullable, "NULL = 无配置，列必须可空")

	// 0003 的历史冻结快照：head 与它相比只能多出 0004/0005/0006 声明的那三列，
	// 外加 0007 的两张表。
	frozen0003, err := Snapshot("0003")
	require.NoError(t, err)
	// 对照用 **atExpand10** 而不是 contract head：0011 把 group_id/outcome/reason 三行
	// 删掉了，用 head 会让「0003 之后新增的对象」这份清单少掉它们（那三行的存在性
	// 由 0007/0008 的 expand 段与本函数的 down 链证明）。
	require.Empty(t, catalog.Missing(frozen0003, atExpand10), "0003 冻结快照的对象必须全部还在 expand head 里")
	// 0003 之后新增的对象 = 0004/0005/0006 各一列 + 0007 的两张表（及其列/索引/约束）
	// + 0008 的选择器/语义参数列、七个观测事实列与 account_conditions 表。
	// 逐条列举而不是写死总数：新增迁移时这里会因为「多了一条没被认领的条目」而红，
	// 提醒作者显式登记它——那正是这条断言的价值。
	addedAfter0003 := catalog.Missing(atExpand10, frozen0003)
	claimed := []string{
		"column|template_exts|attnum=7|name=request_patch|type=jsonb|notnull=false|identity=|generated=|collation=|default=",
		"column|accounts|attnum=21|name=failure_epoch|type=bigint|notnull=true|identity=|generated=|collation=|default=1",
	}
	var unclaimed []string
	// claimedPrev 记录「上一行已被认领」：catalog 指纹是**每对象一行**，但 PG 的
	// pg_get_constraintdef 会把长 CHECK 折成多行（0008 的三维形状 CHECK 就是），
	// 折出来的续行在 Lines() 里紧跟在父对象之后且**不含 `|` 字段分隔符**——它们不是
	// 独立对象，随父对象一起认领（否则会以一堆 `CASE`/`WHEN` 残行形式误报）。
	claimedPrev := false
	for _, obj := range addedAfter0003 {
		if !strings.Contains(obj, "|") {
			require.True(t, claimedPrev, "多行约束定义的续行必须紧跟一个已认领的父对象: %q", obj)
			continue
		}
		claimedPrev = false
		switch {
		case containsString(claimed, obj):
			// 已认领（0004/0005）
			claimedPrev = true
		case strings.HasPrefix(obj, "column|groups|") && strings.Contains(obj, "name=service_tier_force|"):
			// 已认领（0006 tier-force）
			claimedPrev = true
		case strings.HasPrefix(obj, "column|probe_rules|"),
			strings.HasPrefix(obj, "column|probe_rule_state|"),
			strings.HasPrefix(obj, "constraint|probe_rules|"),
			strings.HasPrefix(obj, "constraint|probe_rule_state|"),
			strings.HasPrefix(obj, "index|probe_"),
			strings.HasPrefix(obj, "sequence|probe_rules_"),
			strings.HasPrefix(obj, "table|probe_rules|"),
			strings.HasPrefix(obj, "table|probe_rule_state|"):
			// 已认领（0007 建表 + 0008 在两张表上加的列与约束：0007 的前缀本就覆盖
			// 这两张表的全部新增项，0008 因此不需要新的分支）
			claimedPrev = true
		case strings.HasPrefix(obj, "column|account_conditions|"),
			strings.HasPrefix(obj, "constraint|account_conditions|"),
			strings.HasPrefix(obj, "index|account_conditions"),
			strings.HasPrefix(obj, "table|account_conditions|"):
			// 已认领（0008 的账号级条件投影）
			claimedPrev = true
		case strings.HasPrefix(obj, "column|group_price_overrides|"),
			strings.HasPrefix(obj, "column|group_price_override_rules|"),
			strings.HasPrefix(obj, "constraint|group_price_overrides|"),
			strings.HasPrefix(obj, "constraint|group_price_override_rules|"),
			strings.HasPrefix(obj, "index|group_price_overrides_"),
			strings.HasPrefix(obj, "index|group_price_override_rules_"),
			strings.HasPrefix(obj, "sequence|group_price_override"),
			strings.HasPrefix(obj, "table|group_price_overrides|"),
			strings.HasPrefix(obj, "table|group_price_override_rules|"):
			// 已认领（0009 分组价格覆盖的两张表）
			claimedPrev = true
		default:
			unclaimed = append(unclaimed, obj)
		}
	}
	require.Empty(t, unclaimed, "0003 之后新增的对象必须被某条迁移认领: %v", unclaimed)
	require.Contains(t, addedAfter0003, claimed[0], "0004 只加 template_exts.request_patch")
	require.Contains(t, addedAfter0003, claimed[1], "0005 只加 accounts.failure_epoch")
	require.Contains(t, addedAfter0003,
		"column|groups|attnum=10|name=service_tier_force|type=jsonb|notnull=false|identity=|generated=|collation=|default=",
		"0006 只加 groups.service_tier_force")
	// 0007 的正面证据：两张表真实存在且是**普通表**（不入分区父表）。
	require.True(t, relationExists(t, db, "probe_rules"))
	require.True(t, relationExists(t, db, "probe_rule_state"))
	// 0008 的正面证据：两张表真实存在且是**普通表**（不入分区父表）；父行
	// (group_id, model) 与子行 (override_id, seq) 各有一条唯一索引，FK 级联到 groups。
	require.True(t, relationExists(t, db, "group_price_overrides"))
	require.True(t, relationExists(t, db, "group_price_override_rules"))
	var (
		overridesUnique bool
		rulesUnique     bool
		groupCascades   bool
	)
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes
		                 WHERE schemaname = 'public' AND tablename = 'group_price_overrides'
		                   AND indexname = 'group_price_overrides_group_model' AND indexdef LIKE 'CREATE UNIQUE INDEX%')`).
		Scan(&overridesUnique))
	require.True(t, overridesUnique, "0008 必须有 (group_id, model) 唯一索引")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes
		                 WHERE schemaname = 'public' AND tablename = 'group_price_override_rules'
		                   AND indexname = 'group_price_override_rules_override_seq' AND indexdef LIKE 'CREATE UNIQUE INDEX%')`).
		Scan(&rulesUnique))
	require.True(t, rulesUnique, "0008 必须有 (override_id, seq) 唯一索引（首中即停依赖全序）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_constraint
		                 WHERE conname = 'group_price_overrides_group_fk'
		                   AND confdeltype = 'c')`).
		Scan(&groupCascades))
	require.True(t, groupCascades, "0008 的 group_id 外键必须 ON DELETE CASCADE")

	// 0008 的正面证据：选择器与语义参数列、七个观测事实列、account_conditions 表
	// 与其词汇 CHECK 真的落地。逐列断言（而不是只数一次 SHOW COLUMNS）：0008 的
	// 价值全在「这些列存在且名字正确」——拼错一个列名，raw SQL 面要到运行期才 42703。
	for _, col := range []struct{ table, name, typ string }{
		{"probe_rules", "targets", "jsonb"},
		{"probe_rules", "format", "character varying"},
		{"probe_rules", "kind", "character varying"},
		{"probe_rules", "latency_budget_ms", "integer"},
		{"probe_rule_state", "availability_status", "character varying"},
		{"probe_rule_state", "assertion_status", "character varying"},
		{"probe_rule_state", "latency_ms", "integer"},
		{"probe_rule_state", "status_code", "integer"},
		{"probe_rule_state", "error_class", "character varying"},
		{"probe_rule_state", "preview_truncated", "boolean"},
		{"probe_rule_state", "probed_at", "timestamp with time zone"},
		{"account_conditions", "observed_generation", "bigint"},
	} {
		var typ string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT data_type FROM information_schema.columns
			  WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2`,
			col.table, col.name).Scan(&typ), "0008 必须加列 %s.%s", col.table, col.name)
		require.Equal(t, col.typ, typ, "%s.%s 的类型", col.table, col.name)
	}
	// probed_at 必须可空：遗留行（0008 之前写下的状态格）没有观测时刻，NULL = 「从未真探过」。
	var probedNullable string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT is_nullable FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'probe_rule_state' AND column_name = 'probed_at'`).
		Scan(&probedNullable))
	require.Equal(t, "YES", probedNullable, "probed_at 必须可空（遗留行没有真观测时刻）")
	// account_conditions 的外键方向：删账号必须级联删条件（不留孤儿投影）。
	var cascadeRule string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT rc.delete_rule
		   FROM information_schema.table_constraints tc
		   JOIN information_schema.referential_constraints rc ON rc.constraint_name = tc.constraint_name
		  WHERE tc.constraint_schema = 'public' AND tc.constraint_name = 'account_conditions_account_fk'`).
		Scan(&cascadeRule))
	require.Equal(t, "CASCADE", cascadeRule, "account_conditions.account_id 必须 ON DELETE CASCADE")

	// 0010 的正面证据：阈值列在、默认 3、非空，双向 CHECK 真的拒两个非法组合。
	// （默认值 3 与 domain.ProbeDefaultDegradedThreshold 的相等由
	// TestProbeThresholdDefaults 在 repository 侧锚定——两处不重复断言同一个数字。）
	var thresholdDefault string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT column_default FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'probe_rules' AND column_name = 'degraded_threshold'`).
		Scan(&thresholdDefault))
	require.Equal(t, "3", thresholdDefault, "0010 的 ADD COLUMN 必须带 DEFAULT 3（存量 answer 规则的历史口径）")
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold)
		 VALUES (0, 'threshold-zero-answer', 'm', 'p', 60, 'answer', 0)`)
	require.Error(t, err, "kind=answer 且阈值 0 必须被 CHECK 拒绝（0 会让每次探测都判降智）")
	require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk")
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, latency_budget_ms, degraded_threshold)
		 VALUES (0, 'threshold-latency-three', 'm', 'p', 60, 'latency', 1500, 3)`)
	require.Error(t, err, "kind<>answer 且阈值非 0 必须被 CHECK 拒绝（假旋钮）")
	require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk")
	// 列默认 3 是**答**规则的口径，对 kind<>'answer' 的行不合法：写面必须显式写 0，
	// 不能靠列默认（`ADD COLUMN … DEFAULT 3` 只服务存量 answer 行的回填口径）。
	// 这是 0010 的一个显式后果，钉在这里以免有人把「写面漏传阈值」当成 DB 的职责。
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, latency_budget_ms)
		 VALUES (0, 'threshold-latency-default', 'm', 'p', 60, 'latency', 1500)`)
	require.Error(t, err, "kind<>answer 依赖列默认 3 必须被拒（写面必须显式传 0）")
	require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk")
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, latency_budget_ms, degraded_threshold)
		 VALUES (0, 'threshold-latency-zero', 'm', 'p', 60, 'latency', 1500, 0)`)
	require.NoError(t, err, "kind<>answer + 显式阈值 0 必须合法")

	// 0012 的种子回填需要一条 **answer** 存量行（阈值落在 0010 的 1..100 域内）：
	// 回填把 `degraded_threshold` 翻译成 `probe.quality` 的 when，只有 `> 0` 的行命中。
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold)
		 VALUES (0, 'labels-seed-answer', 'm', 'p', 60, 'answer', 5)`)
	require.NoError(t, err, "0010 的 CHECK 允许 answer 行的 5")

	// —— 0011（contract）+ 0012（expand）段：显式 AllowContract 才能应用 0011 ——
	expandRes, err = Up(ctx, db, UpOptions{Target: 12, AllowContract: true})
	require.NoError(t, err)
	require.Equal(t, int64(12), expandRes.To)
	require.Len(t, expandRes.Applied, 2, "这一段只允许应用 0011 与 0012")
	require.Equal(t, int64(11), expandRes.Applied[0].Version, "0011 是 contract")
	require.Equal(t, int64(12), expandRes.Applied[1].Version, "0012 是 expand")
	require.Equal(t, versionRange(1, 12), appliedVersions(t, db), "0001..0012 全部应用")
	atExpand12, err := Inspect(ctx, db)
	require.NoError(t, err)
	// 两个迁移各自的方向（这一步跨了 0011 + 0012，所以按**对象集合**分别认领，而不是
	// 笼统的「形状变了」）：
	//   - 10 → 12 被删的只能是 0011 的那批（outcome/reason/group_id + 旧部分索引）；
	//   - 10 → 12 被加的只能是 0012 的两个对象（labels 列 + shape CHECK）。
	// 任何一边多出一条，都说明「这一段的某条迁移干了不属于它的事」。
	for _, obj := range catalog.Missing(atExpand10, atExpand12) {
		require.True(t,
			strings.Contains(obj, "outcome") || strings.Contains(obj, "reason") ||
				strings.Contains(obj, "group_id") || strings.Contains(obj, "probe_rule_state_degraded"),
			"0011 只允许删 outcome/reason/group_id 与旧部分索引，多删了: %q", obj)
	}
	require.NotEmpty(t, catalog.Missing(atExpand10, atExpand12), "0011 必须真的删了对象（否则这一步是空话）")
	addedBy0012 := catalog.Missing(atExpand12, atExpand10)
	require.Len(t, addedBy0012, 2, "0012 只加两个对象（labels 列 + shape CHECK）: %v", addedBy0012)
	require.Contains(t, strings.Join(addedBy0012, "\n"), "name=labels", "0012 必须加 labels 列")
	require.Contains(t, strings.Join(addedBy0012, "\n"), "probe_rules_labels_shape_chk",
		"0012 必须加 shape CHECK")

	// 0012 的正面证据：labels 列 jsonb + NOT NULL + DEFAULT '{}'、shape CHECK 在；
	// 种子回填只命中 `degraded_threshold > 0`（⇒ kind='answer'）的行，非 answer 行保持 {}。
	var labelsType, labelsNullable, labelsDefault string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT data_type, is_nullable, column_default FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'probe_rules' AND column_name = 'labels'`).
		Scan(&labelsType, &labelsNullable, &labelsDefault))
	require.Equal(t, "jsonb", labelsType, "0012 必须把 labels 加成 jsonb 列")
	require.Equal(t, "NO", labelsNullable, "labels 必须 NOT NULL（空对象 = 不声明 label，不是 NULL）")
	require.Equal(t, "'{}'::jsonb", labelsDefault, "储值行的默认值必须是空对象")
	var seedJSON, latencyJSON string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT labels::text FROM public.probe_rules WHERE name = 'labels-seed-answer'`).Scan(&seedJSON))
	require.JSONEq(t,
		`{"probe.quality":{"value":"degraded","when":{"min_consecutive_answer_failures":5}}}`,
		seedJSON, "0012 的回填必须把旧列阈值翻译成种子 label（幂等键 labels='{}'）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT labels::text FROM public.probe_rules WHERE name = 'threshold-latency-zero'`).Scan(&latencyJSON))
	require.JSONEq(t, `{}`, latencyJSON, "非 answer 行的阈值恒 0 ⇒ 不回填（保持空对象）")

	// —— contract 段：显式 AllowContract 才执行 0013 ——
	contractRes, err := Up(ctx, db, UpOptions{Target: 13, AllowContract: true})
	require.NoError(t, err)
	require.Equal(t, int64(13), contractRes.To)
	require.Len(t, contractRes.Applied, 1, "expand 段已经跑到 12，这一段只允许应用 0013")
	require.Equal(t, int64(13), contractRes.Applied[0].Version)

	// 0013 的形状 on the fly 捕获成 atHead13：0014 的 down 唯一可比的锚（0013 是
	// contract，0014 是它之后的纯 expand，没有独立快照）。
	atHead13, err := Inspect(ctx, db)
	require.NoError(t, err)
	want0013, err := Snapshot("0013")
	require.NoError(t, err)
	// contract 段**不**能进 ExpandOnly（它就是收缩），因此它只由 0013 快照钉住：
	// 两个方向的 Missing 都为空 + Static 逐字节相等。
	require.Empty(t, catalog.Missing(want0013, atHead13), "0013 快照的对象必须全部在 atHead13 里")
	require.Empty(t, catalog.Missing(atHead13, want0013), "atHead13 不得超出 0013 快照（重跑快照生成）")
	require.Equal(t, want0013.Static, atHead13.Static, "atHead13 必须与 0013 快照逐字节相等")
	require.NotEmpty(t, catalog.Missing(atExpand12, atHead13), "0013 必须真的收缩（否则 contract 段是空话）")
	require.Empty(t, catalog.Missing(atHead13, atExpand12), "0013 只能删对象，不得新增（新增属 expand 的职责）")

	// —— contract 之后的连续 expand 段（0014 / 0015）；两条迁移各自捕获形状 ——
	expand14Res, err := Up(ctx, db, UpOptions{Target: 14})
	require.NoError(t, err)
	require.Equal(t, int64(14), expand14Res.To)
	require.Len(t, expand14Res.Applied, 1, "0014 与 0015 是两条独立迁移，分段捕获各自的形状")
	require.Equal(t, int64(14), expand14Res.Applied[0].Version)

	at0014, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.True(t, relationColumnExists(t, db, "price_entries", "cache_write_1h_per_m"),
		"0014 必须给 price_entries 加 1h 价列")
	require.False(t, relationColumnExists(t, db, "usage_logs", "cache_creation_1h_tokens"),
		"0014 不得顺手加 0015 的列（两条迁移各自只管自己的表）")
	require.Empty(t, catalog.Missing(atHead13, at0014), "0014 只能加对象（不删）")
	require.NotEmpty(t, catalog.Missing(at0014, atHead13), "0014 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(atHead13, at0014), "I3: 0014 只加对象，不得删/改类型/加 UNIQUE")

	res15, err := Up(ctx, db, UpOptions{Target: 15})
	require.NoError(t, err)
	require.Equal(t, int64(15), res15.To)
	require.Len(t, res15.Applied, 1, "0015 是 0014 之后的独立 expand")
	require.Equal(t, int64(15), res15.Applied[0].Version)

	at0015, err := Inspect(ctx, db)
	require.NoError(t, err)
	// 0015 只给 usage_logs 表尾追加两列，剩余列的 attnum 不漂移 ⇒ 判据是快照双向 +
	// Static 逐字节（0014 的列已在上一段被覆盖）。
	wantHead, err := Snapshot("0015")
	require.NoError(t, err)
	require.Empty(t, catalog.Missing(wantHead, at0015), "0015 快照的对象必须全部在 at0015 里")
	require.Empty(t, catalog.Missing(at0015, wantHead), "at0015 不得超出 0015 快照（重跑快照生成）")
	require.Equal(t, wantHead.Static, at0015.Static, "0015 快照必须与空库跑到 15 的 Static 逐字节相等")
	// at0014 → at0015：0015 只加不删（usage_logs 表尾两列）。
	require.Empty(t, catalog.Missing(at0014, at0015), "0015 只能加对象：at0014 的每个对象必须还在 at0015 里")
	require.NotEmpty(t, catalog.Missing(at0015, at0014), "0015 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(at0014, at0015), "I3: 0015 只加对象，不得删/改类型/加 UNIQUE")
	require.True(t, relationColumnExists(t, db, "usage_logs", "cache_creation_1h_tokens"),
		"0015 必须给 usage_logs 加 1h token 列")
	require.True(t, relationColumnExists(t, db, "usage_logs", "price_cache_creation_1h_millis"),
		"0015 必须给 usage_logs 加 1h 单价快照列")

	// —— expand 段（0016）：金额单位整体缩放（纯数据迁移，无 DDL） ——
	// 判据 = catalog **逐字节不变**（任何人不小心在 0016 里加了一条 ALTER，这里立刻红，
	// 而不会等到某次 adopt 收不下库）；它的快照与 0015 **逐字节相同**（两个文件都必须在）。
	moneyRes, err := Up(ctx, db, UpOptions{Target: 16})
	require.NoError(t, err)
	require.Equal(t, int64(16), moneyRes.To)
	require.Len(t, moneyRes.Applied, 1, "0016 是 0015 之后单独的一条（纯数据）迁移")
	require.Equal(t, int64(16), moneyRes.Applied[0].Version)

	at0016, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0015.Static, at0016.Static, "0016 是纯数据迁移：catalog 必须与 at0015 逐字节相同")
	want0016, err := Snapshot("0016")
	require.NoError(t, err)
	require.Equal(t, want0016.Static, at0016.Static, "0016 快照必须与空库跑到 16 的 Static 逐字节相等")
	require.Equal(t, wantHead.Static, want0016.Static, "0016 是纯数据迁移：它的快照必须与 0015 快照逐字节相同")

	// —— expand 段（0017）：组织政策轴三表 + 两个部分唯一索引 ——
	res17, err := Up(ctx, db, UpOptions{Target: 17})
	require.NoError(t, err)
	require.Equal(t, int64(17), res17.To)
	require.Len(t, res17.Applied, 1, "0017 是 0016 之后单独的一条 expand")
	require.Equal(t, int64(17), res17.Applied[0].Version)

	at0017, err := Inspect(ctx, db)
	require.NoError(t, err)
	// at0016 → at0017：0017 只建三张新表（新表自带的 PK/唯一索引/FK 都算新对象），
	// 不动任何既有表。
	require.Empty(t, catalog.Missing(at0016, at0017), "0017 只能加对象：at0016 的每个对象必须还在 at0017 里")
	require.NotEmpty(t, catalog.Missing(at0017, at0016), "0017 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(at0016, at0017), "I3: 0017 只加对象，不得删/改类型/加 UNIQUE")
	for _, table := range []string{"organizations", "org_members", "org_group_assignments"} {
		require.True(t, relationExists(t, db, table), "0017 必须建 %s", table)
	}

	// —— expand 段（0018）：usage_logs 付款主体两列 + 一条合并的 NOT VALID CHECK ——
	res18, err := Up(ctx, db, UpOptions{Target: 18})
	require.NoError(t, err)
	require.Equal(t, int64(18), res18.To)
	require.Len(t, res18.Applied, 1, "0018 是 0017 之后单独的一条 expand")
	require.Equal(t, int64(18), res18.Applied[0].Version)

	at0018, err := Inspect(ctx, db)
	require.NoError(t, err)
	// at0017 → at0018：0018 只给 usage_logs 表尾追加两列 + 一条 NOT VALID CHECK，
	// 不动任何既有表/列。
	require.Empty(t, catalog.Missing(at0017, at0018), "0018 只能加对象：at0017 的每个对象必须还在 at0018 里")
	require.NotEmpty(t, catalog.Missing(at0018, at0017), "0018 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(at0017, at0018), "I3: 0018 只加对象，不得删/改类型/加 UNIQUE")
	require.True(t, relationColumnExists(t, db, "usage_logs", "payer_kind"),
		"0018 必须给 usage_logs 加付款主体 kind 列")
	require.True(t, relationColumnExists(t, db, "usage_logs", "payer_id"),
		"0018 必须给 usage_logs 加付款主体 id 列")
	// 约束在 0018 落地时必须 **NOT VALID**（VALIDATE 属 0019：同事务校验会把
	// ACCESS EXCLUSIVE 持到 commit；P2 的验收判据就是 convalidated=false）。
	var payerCheckValidated bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT convalidated FROM pg_constraint WHERE conname = 'usage_logs_payer_check'`).
		Scan(&payerCheckValidated))
	require.False(t, payerCheckValidated,
		"0018 只建 NOT VALID 约束：VALIDATE 属 0019（提前 VALIDATE = 全表扫描锁在 ADD COLUMN 的锁内）")

	// —— expand 段（0019）：组织资金面（两表 + 成员四列 + 组织车道部分索引）+
	// 0018 那条 CHECK 的 VALIDATE ——
	res19, err := Up(ctx, db, UpOptions{Target: 19})
	require.NoError(t, err)
	require.Equal(t, int64(19), res19.To)
	require.Len(t, res19.Applied, 1, "0019 是 0018 之后单独的一条 expand")
	require.Equal(t, int64(19), res19.Applied[0].Version)

	at0019, err := Inspect(ctx, db)
	require.NoError(t, err)
	// at0018 → at0019：0019 只加对象（两表 + 四列 + 一个部分索引）——除 VALIDATE 把
	// 那条既有 CHECK 的 catalog 行改写（validated 位 + NOT VALID 后缀）之外不动任何
	// 既有对象。比较前先剥掉那两个校验标记（EXPAND 判据只应看见新增对象）。
	at0018NoValidation := stripConstraintValidation(at0018)
	at0019NoValidation := stripConstraintValidation(at0019)
	require.Empty(t, catalog.Missing(at0018NoValidation, at0019NoValidation),
		"0019 只能加对象：at0018 的每个对象必须还在 at0019 里")
	require.NotEmpty(t, catalog.Missing(at0019NoValidation, at0018NoValidation),
		"0019 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(at0018NoValidation, at0019NoValidation),
		"I3: 0019 只加对象，不得删/改类型/加 UNIQUE")
	for _, table := range []string{"org_wallets", "org_balance_logs"} {
		require.True(t, relationExists(t, db, table), "0019 必须建 %s", table)
	}
	for _, col := range []string{"use_org_balance", "fallback_personal", "spend_limit_millis", "spend_used_millis"} {
		require.True(t, relationColumnExists(t, db, "org_members", col), "0019 必须给 org_members 加 %s", col)
	}
	require.True(t, relationColumnExists(t, db, "org_wallets", "settled_cost_total"),
		"0019 必须给 org_wallets 加封账累加器 settled_cost_total")
	var orgLaneIndexExists bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes
		                 WHERE schemaname = 'public' AND indexname = 'usagelog_org_unbilled_id')`).
		Scan(&orgLaneIndexExists))
	require.True(t, orgLaneIndexExists, "0019 必须建组织车道部分索引 usagelog_org_unbilled_id")
	// 0019 的第一条语句必须是 VALIDATE（锁语义；见 0019 up 文件头）：这里 convalidated
	// 必须翻成 true——这是 0019 存在的另一半理由。
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT convalidated FROM pg_constraint WHERE conname = 'usage_logs_payer_check'`).
		Scan(&payerCheckValidated))
	require.True(t, payerCheckValidated, "0019 必须 VALIDATE usage_logs_payer_check（独立事务只持 ShareUpdateExclusive）")

	// —— expand 段（0020）：组织邀请 org_invites + 组织审计 org_audit_log 两表 ——
	res20, err := Up(ctx, db, UpOptions{Target: 20})
	require.NoError(t, err)
	require.Equal(t, int64(20), res20.To)
	require.Len(t, res20.Applied, 1, "0020 是 0019 之后单独的一条 expand")
	require.Equal(t, int64(20), res20.Applied[0].Version)

	at0020, err := Inspect(ctx, db)
	require.NoError(t, err)
	// at0019 → at0020：0020 只建两张新表（表自带的 PK/部分唯一索引/FK 都算新对象），
	// 不动任何既有表/列。
	require.Empty(t, catalog.Missing(at0019, at0020),
		"0020 只能加对象：at0019 的每个对象必须还在 at0020 里")
	require.NotEmpty(t, catalog.Missing(at0020, at0019),
		"0020 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(at0019, at0020),
		"I3: 0020 只加对象，不得删/改类型/加 UNIQUE")
	for _, table := range []string{"org_invites", "org_audit_log"} {
		require.True(t, relationExists(t, db, table), "0020 必须建 %s", table)
	}
	for _, col := range []string{"email_normalized", "invited_by", "status", "token_hash", "expires_at", "accepted_at"} {
		require.True(t, relationColumnExists(t, db, "org_invites", col), "0020 必须给 org_invites 建 %s", col)
	}
	for _, col := range []string{"actor_id", "action", "target_user_id", "prev_amount", "request_key"} {
		require.True(t, relationColumnExists(t, db, "org_audit_log", col), "0020 必须给 org_audit_log 建 %s", col)
	}
	var invitesPendingIdx, invitesTokenIdx, auditKeyIdx bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'org_invites_pending')`).
		Scan(&invitesPendingIdx))
	require.True(t, invitesPendingIdx, "0020 必须建 (org_id, email_normalized) WHERE status='pending' 部分唯一索引")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'org_invites_token_hash')`).
		Scan(&invitesTokenIdx))
	require.True(t, invitesTokenIdx, "0020 必须建 token_hash 唯一索引（按 token accept 的结构前提）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'org_audit_log_request_key')`).
		Scan(&auditKeyIdx))
	require.True(t, auditKeyIdx, "0020 必须建 (org_id, request_key) WHERE request_key IS NOT NULL 部分唯一索引")

	// —— 0021 段：组织报表面（usage_org_group_hourly 分区父表 + 两个 (org_id) 索引）——
	// 0023 把 head 推到 23 ⇒ 0021/0022 都是「中间形状」：先升到 21 捕获 at0021（0022 的
	// down 唯一可比的锚），再升到 22 捕获 at0022（0023 的 down 唯一可比的锚），最后单步升 head。
	res21, err := Up(ctx, db, UpOptions{Target: 21})
	require.NoError(t, err)
	require.Equal(t, int64(21), res21.To)
	require.Len(t, res21.Applied, 1, "0021 是 0020 之后单独的一条 expand")
	require.Equal(t, int64(21), res21.Applied[0].Version)

	at0021, err := Inspect(ctx, db)
	require.NoError(t, err)
	// 0021.catalog.txt 的唯一逐字节锚（down 链比的是本段运行期捕获的 at0021，不是快照文件）。
	want0021, err := Snapshot("0021")
	require.NoError(t, err)
	require.Equal(t, want0021.Static, at0021.Static,
		"0021 快照必须与停在 0021 的库逐字节相等（0021.catalog.txt 的唯一锚）")
	// at0020 → at0021：0021 建一张分区父表 + 两个索引（不加列到既有表），且不得删/改任何既有对象。
	require.Empty(t, catalog.Missing(at0020, at0021),
		"0021 只能加对象：at0020 的每个对象必须还在 at0021 里")
	require.NotEmpty(t, catalog.Missing(at0021, at0020),
		"0021 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(at0020, at0021),
		"I3: 0021 只加对象，不得删/改类型/加 UNIQUE")
	require.True(t, relationExists(t, db, "usage_org_group_hourly"),
		"0021 必须建组织×分组×小时桶表")
	// P5 fix round1（F1）：该表必须是**分区父表**（relkind='p'，PARTITION BY RANGE
	// (bucket_time)）——非分区 + 有界 DELETE 的保留策略在约 50 个满活跃组织处饱和。
	// 迁移只建父表：分区实例由启动期 EnsureAllTablePartitions 预建（本断言同时钉住
	// 「迁移不得造任何分区实例」，TestUpMatchesHeadSnapshot 的 Dynamic.Partitions 空）。
	var bucketPartitioned bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT c.relkind = 'p' FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = 'public' AND c.relname = 'usage_org_group_hourly'`).Scan(&bucketPartitioned))
	require.True(t, bucketPartitioned, "0021 的 usage_org_group_hourly 必须是分区父表（relkind='p'）")
	var bucketPartKey string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT a.attname FROM pg_partitioned_table pt
		   JOIN pg_class c ON c.oid = pt.partrelid
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		   JOIN pg_attribute a ON a.attrelid = pt.partrelid AND a.attnum = pt.partattrs[0]
		  WHERE n.nspname = 'public' AND c.relname = 'usage_org_group_hourly'`).Scan(&bucketPartKey))
	require.Equal(t, "bucket_time", bucketPartKey,
		"分区键必须是 bucket_time（按天分区；retention 按分区名日期 DROP）")
	var bucketPartitionCount int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_inherits i
		   JOIN pg_class p ON p.oid = i.inhparent
		   JOIN pg_namespace n ON n.oid = p.relnamespace
		  WHERE n.nspname = 'public' AND p.relname = 'usage_org_group_hourly'`).Scan(&bucketPartitionCount))
	require.Zero(t, bucketPartitionCount,
		"迁移只建分区父表，不得建具体日分区（分区由 EnsureAllTablePartitions 预建）")
	for _, col := range []string{
		"org_id", "bucket_time", "group_id",
		"request_count", "error_count", "cost",
		"input_tokens", "output_tokens", "total_tokens", "updated_at",
	} {
		require.True(t, relationColumnExists(t, db, "usage_org_group_hourly", col),
			"0021 必须给 usage_org_group_hourly 建 %s 列", col)
	}
	// K16-③「小时存、日读」：桶时间列必须是 timestamptz（日粒度列会被旧日桶写法
	// 拖回「每轮整天重算」，round-1 已否决；该事实在 DDL 冻结 + 结构门双钉）。
	var bucketTimeType string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT data_type FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'usage_org_group_hourly'
		    AND column_name = 'bucket_time'`).Scan(&bucketTimeType))
	require.Equal(t, "timestamp with time zone", bucketTimeType,
		"usage_org_group_hourly.bucket_time 必须是 timestamptz（小时桶，读时合成日）")
	for _, idx := range []string{
		"org_balance_logs_org_id", "org_audit_log_org_id",
	} {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`,
			idx).Scan(&exists), "0021 必须建索引 %s", idx)
		require.True(t, exists, "0021 必须建索引 %s", idx)
	}
	// P5 r2：r1 的 `usagelog_org_payer_created_at` 部分索引**作废**（统计面不再读
	// usage_logs，K15）——留在 head 上就是给一条没人查的索引付写放大。
	var reportIndexGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM pg_indexes
		                     WHERE schemaname = 'public' AND indexname = 'usagelog_org_payer_created_at')`).
		Scan(&reportIndexGone))
	require.True(t, reportIndexGone, "r1 的 usagelog_org_payer_created_at 不得存在于 head（K15 作废）")

	// —— 0022 段：temp_balances 未过期正额部分索引（纯 expand）——
	res22, err := Up(ctx, db, UpOptions{Target: 22})
	require.NoError(t, err)
	require.Equal(t, int64(22), res22.To)
	require.Len(t, res22.Applied, 1, "0022 是 0021 之后单独的一条 expand")
	require.Equal(t, int64(22), res22.Applied[0].Version)

	at0022, err := Inspect(ctx, db)
	require.NoError(t, err)
	// 0022.catalog.txt 的逐字节锚（down 链比的是本段运行期捕获的 at0022，不是快照文件）。
	want0022, err := Snapshot("0022")
	require.NoError(t, err)
	require.Equal(t, want0022.Static, at0022.Static,
		"0022 快照必须与停在 0022 的库逐字节相等（0022.catalog.txt 的锚）")
	// at0021 → at0022：0022 只加一条 temp_balances 未过期正额部分索引（不改任何既有表/列/
	// 约束，也不删 0001 的 (user_id, expires_at) 索引）。
	require.Empty(t, catalog.Missing(at0021, at0022),
		"0022 只能加对象：at0021 的每个对象必须还在 at0022 里")
	require.NotEmpty(t, catalog.Missing(at0022, at0021),
		"0022 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(at0021, at0022),
		"I3: 0022 只加对象，不得删/改类型/加 UNIQUE")
	var grantIndexExists bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'tempbalance_active_grant')`).
		Scan(&grantIndexExists))
	require.True(t, grantIndexExists, "0022 必须建 tempbalance_active_grant 部分索引")

	// —— 0023 段：订阅制地基（四张新表 + orders 四列，纯 expand）——
	// 0024 把 head 推到 24 ⇒ 0023 成了「中间形状」：先升到 23 捕获 at0023（0024 的 down
	// 唯一可比的锚），再单步升 0024（contract，必须显式 AllowContract）。
	res23, err := Up(ctx, db, UpOptions{Target: 23})
	require.NoError(t, err)
	require.Equal(t, int64(23), res23.To)
	require.Len(t, res23.Applied, 1, "0023 是 0022 之后单独的一条 expand")
	require.Equal(t, int64(23), res23.Applied[0].Version)

	atHead, err := Inspect(ctx, db)
	require.NoError(t, err)
	wantHead23, err := Snapshot("0023")
	require.NoError(t, err)
	require.Empty(t, catalog.Missing(wantHead23, atHead), "0023 快照的对象必须全部在停在 23 的库里")
	require.Empty(t, catalog.Missing(atHead, wantHead23), "停在 23 的库不得超出 0023 快照（重跑快照生成）")
	require.Equal(t, wantHead23.Static, atHead.Static, "0023 快照必须与停在 23 的库的 Static 逐字节相等")
	// at0022 → atHead：0023 只建四张新表 + 给既有表 orders 加四列/三条 CHECK/一条 FK/
	// 一条普通索引（不改任何既有列定义、不删任何既有对象、不在既有表上建 UNIQUE）。
	require.Empty(t, catalog.Missing(at0022, atHead),
		"0023 只能加对象：at0022 的每个对象必须还在 at0022+0023 里")
	require.NotEmpty(t, catalog.Missing(atHead, at0022),
		"0023 必须真的加对象（否则 expand 段是空话）")
	require.Empty(t, catalog.ExpandOnly(at0022, atHead),
		"I3: 0023 只加对象，不得删/改类型/在既有表上加 UNIQUE")
	for _, table := range []string{
		"subscription_plans", "subscriptions", "subscription_cycles", "subscription_events",
	} {
		require.True(t, relationExists(t, db, table), "0023 必须建 %s", table)
		// 四张表都是普通表（relkind='r'）：不进分区 allowlist、没有日分区可预建/DROP。
		var relkind string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			  WHERE n.nspname = 'public' AND c.relname = $1`, table).Scan(&relkind))
		require.Equal(t, "r", relkind,
			"%s 必须是普通表（relkind='r'，不入 catalog.PartitionParents）", table)
	}
	for _, col := range []string{"kind", "subscription_id", "cycle_index", "segment"} {
		require.True(t, relationColumnExists(t, db, "orders", col),
			"0023 必须给 orders 加 %s 列", col)
	}

	// 0011 的契约生效：三列与旧部分索引在 23 上确实不存在（A2 另有 information_schema
	// 正向查询；这里是升级路径上的本地证据——依赖对象（CHECK/FK）随列一起消失）。
	for _, gone := range []struct{ table, column string }{
		{"probe_rule_state", "outcome"},
		{"probe_rule_state", "reason"},
		{"probe_rules", "group_id"},
	} {
		var stillThere bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			                 WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2)`,
			gone.table, gone.column).Scan(&stillThere))
		require.False(t, stillThere, "%s.%s 必须在 head 上不存在（0011）", gone.table, gone.column)
	}
	var degradedIndexGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM pg_indexes
		                     WHERE schemaname = 'public' AND indexname = 'probe_rule_state_degraded')`).
		Scan(&degradedIndexGone))
	require.True(t, degradedIndexGone, "probe_rule_state_degraded 必须在 head 上不存在（0011）")

	// —— 0024（contract）：外键动作 + 两条部分唯一 + 一条部分索引 ——
	res24, err := Up(ctx, db, UpOptions{Target: 24, AllowContract: true})
	require.NoError(t, err)
	require.Equal(t, int64(24), res24.To)
	require.Len(t, res24.Applied, 1)
	require.Equal(t, int64(24), res24.Applied[0].Version)

	atHead24, err := Inspect(ctx, db)
	require.NoError(t, err)
	wantHead24, err := Snapshot("0024")
	require.NoError(t, err)
	require.Empty(t, catalog.Missing(wantHead24, atHead24), "0024 快照的对象必须全部在 24 库里")
	require.Empty(t, catalog.Missing(atHead24, wantHead24), "24 库不得超出 0024 快照")
	require.Equal(t, wantHead24.Static, atHead24.Static, "0024 快照必须与空库跑到 24 的 Static 逐字节相等")
	// at0023 → at0024：0024 加三条索引（两条部分唯一 + 一条部分普通索引），并**改写**
	// 既有外键的动作（catalog 的 constraint 行 `def=` 从 NO ACTION 变成 ON DELETE CASCADE）
	// ⇒ ExpandOnly 必须报出收紧，且反向的 Missing（at0023 有、at0024 没有）非空 ——
	// 后者正是「旧外键定义的那一行被替换掉了」的机械证据。
	require.NotEmpty(t, catalog.Missing(atHead24, atHead),
		"0024 必须真的加对象（三条索引，否则 contract 段是空话）")
	require.NotEmpty(t, catalog.ExpandOnly(atHead, atHead24),
		"0024 是 contract：既有表 orders 上的新 UNIQUE 与既有外键的动作变更必须被判成 tightening")
	rewritten := catalog.Missing(atHead, atHead24)
	require.Contains(t, strings.Join(rewritten, "\n"), "name=temp_balances_users_temp_balances",
		"0024 之后 0023 的 NO ACTION 外键定义那一行必须消失（被 CASCADE 形态替换）")
	for _, index := range []string{
		"orders_one_pending_subscription_per_user",
		"orders_one_pending_segment",
		"orders_subscription_slot",
	} {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`,
			index).Scan(&exists), "0024 必须建索引 %s", index)
		require.True(t, exists, "0024 必须建索引 %s", index)
	}
	var tempDeltype string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&tempDeltype))
	require.Equal(t, "c", tempDeltype, "0024 必须把 temp_balances → users 的 ON DELETE 改成 CASCADE（D9）")

	// —— 0025（expand）：账号新增两列，不抬 contract 水位 ——
	res25, err := Up(ctx, db, UpOptions{Target: 25})
	require.NoError(t, err)
	require.Equal(t, int64(25), res25.To)
	require.Len(t, res25.Applied, 1)
	require.Equal(t, int64(25), res25.Applied[0].Version)
	atHead25, err := Inspect(ctx, db)
	require.NoError(t, err)
	wantHead25, err := Snapshot("0025")
	require.NoError(t, err)
	require.Equal(t, wantHead25.Static, atHead25.Static)
	require.Empty(t, catalog.ExpandOnly(atHead24, atHead25))
	require.NotEmpty(t, catalog.Missing(atHead25, atHead24))

	// —— 0026（expand）：只增加 err_logs 三列 ——
	res26, err := Up(ctx, db, UpOptions{Target: 26})
	require.NoError(t, err)
	require.Equal(t, int64(26), res26.To)
	require.Len(t, res26.Applied, 1)
	require.Equal(t, int64(26), res26.Applied[0].Version)
	atHead26, err := Inspect(ctx, db)
	require.NoError(t, err)
	wantHead26, err := Snapshot("0026")
	require.NoError(t, err)
	require.Equal(t, wantHead26.Static, atHead26.Static)
	require.Empty(t, catalog.ExpandOnly(atHead25, atHead26))
	require.Len(t, catalog.Missing(atHead26, atHead25), 3)

	// —— 0027（expand）：只增加 orders 的一个可空列，不新增索引 ——
	res27, err := Up(ctx, db, UpOptions{Target: 27})
	require.NoError(t, err)
	require.Equal(t, int64(27), res27.To)
	require.Len(t, res27.Applied, 1)
	require.Equal(t, int64(27), res27.Applied[0].Version)
	atHead27, err := Inspect(ctx, db)
	require.NoError(t, err)
	wantHead27, err := Snapshot("0027")
	require.NoError(t, err)
	require.Equal(t, wantHead27.Static, atHead27.Static)
	require.Empty(t, catalog.ExpandOnly(atHead26, atHead27))
	require.Len(t, catalog.Missing(atHead27, atHead26), 1)

	// —— 0028（expand）：删除时额度证明、集合水位与活号索引 ——
	res28, err := Up(ctx, db, UpOptions{Target: 28})
	require.NoError(t, err)
	require.Equal(t, int64(28), res28.To)
	require.Len(t, res28.Applied, 1)
	require.Equal(t, int64(28), res28.Applied[0].Version)
	atHead28, err := Inspect(ctx, db)
	require.NoError(t, err)
	wantHead28, err := Snapshot("0028")
	require.NoError(t, err)
	require.Equal(t, wantHead28.Static, atHead28.Static)
	require.Empty(t, catalog.ExpandOnly(atHead27, atHead28))
	require.Len(t, catalog.Missing(atHead28, atHead27), 10, "1 表、3 列、4 约束、2 索引（含水位主键）")

	// —— 0029（expand）：人工订单凭证，唯一约束仅在新表上 ——
	headRes, err := Up(ctx, db, UpOptions{})
	require.NoError(t, err)
	require.Equal(t, head, headRes.To)
	require.Len(t, headRes.Applied, 1)
	require.Equal(t, head, headRes.Applied[0].Version)
	require.Equal(t, PhaseExpand, headRes.Applied[0].Phase)
	atHead29, err := Inspect(ctx, db)
	require.NoError(t, err)
	wantHead29, err := Snapshot("0029")
	require.NoError(t, err)
	require.Equal(t, wantHead29.Static, atHead29.Static)
	require.Empty(t, catalog.ExpandOnly(atHead28, atHead29))
	require.Len(t, catalog.Missing(atHead29, atHead28), 23, "1 表、9 列、9 约束、4 索引（含主键）")

	verdict, err := Verify(ctx, db)
	require.NoError(t, err)
	require.Equal(t, head, verdict.DBHead)
	require.Equal(t, head, verdict.BinaryHead)
	// 判据是「库里至少有所需版本」，不是「恰好等于」：head 可以高于 RequiredVersion
	// （expand 迁移默认不抬水位），两者相等只是在某些版本上碰巧成立。
	require.GreaterOrEqual(t, verdict.DBHead, RequiredVersion, "升到 head 后版本门必须放行")
	require.True(t, verdict.Compatible(), strings.Join(verdict.Problems, "; "))
	require.Equal(t, ModeServe, Decide(verdict).Mode)

	rolled29, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled29.Rolled, 1)
	require.Equal(t, int64(29), rolled29.Rolled[0].Version)
	after0029, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atHead28.Static, after0029.Static, "0029 的 down 必须逐字节恢复 0028")

	rolled28, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled28.Rolled, 1)
	require.Equal(t, int64(28), rolled28.Rolled[0].Version)
	after0028, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atHead27.Static, after0028.Static, "0028 的 down 必须逐字节恢复 0027")

	rolled27, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled27.Rolled, 1)
	require.Equal(t, int64(27), rolled27.Rolled[0].Version)
	after0027, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atHead26.Static, after0027.Static, "0027 的 down 必须逐字节恢复 0026")

	rolled26, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled26.Rolled, 1)
	require.Equal(t, int64(26), rolled26.Rolled[0].Version)
	after0026, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atHead25.Static, after0026.Static, "0026 的 down 必须逐字节恢复 0025")

	rolled25, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled25.Rolled, 1)
	require.Equal(t, int64(25), rolled25.Rolled[0].Version)
	after0025, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atHead24.Static, after0025.Static, "0025 的 down 必须逐字节恢复 0024")

	// 反面（−3）：再回滚 0024（contract：只删三条索引 + 把外键动作改回 NO ACTION）——
	// 形状**逐字节**回到 at0023（DROP INDEX 与同名 DROP/ADD CONSTRAINT 不重建列 ⇒
	// attnum/indkey 不漂移；`pg_get_constraintdef` 对 NO ACTION 不渲染动作文本，与 0001 同形）。
	rolled24, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled24.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(24), rolled24.Rolled[0].Version, "回滚的是最新版本（0024）")
	for _, index := range []string{
		"orders_one_pending_subscription_per_user",
		"orders_one_pending_segment",
		"orders_subscription_slot",
	} {
		var stillThere bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`,
			index).Scan(&stillThere), "0024 down 后索引 %s 不得还在", index)
		require.False(t, stillThere, "0024 的 down 必须删掉 %s", index)
	}
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&tempDeltype))
	require.Equal(t, "a", tempDeltype, "0024 的 down 必须把外键动作改回 NO ACTION")
	after0024, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atHead.Static, after0024.Static,
		"0024 的 down 必须把 catalog 逐字节复原到 at0023（旧 head 快照）")

	// 反面（−2）：再回滚 0023（纯 expand：只删订阅四表与 orders 四列）——形状**逐字节**
	// 回到 at0022（down 只 DROP TABLE / DROP INDEX / DROP COLUMN，不重建既有列 ⇒ attnum 不漂移）。
	rolled23, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled23.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(23), rolled23.Rolled[0].Version, "回滚的是最新版本（0023）")
	for _, table := range []string{
		"subscription_plans", "subscriptions", "subscription_cycles", "subscription_events",
	} {
		require.False(t, relationExists(t, db, table), "0023 的 down 必须删掉 %s", table)
	}
	for _, col := range []string{"kind", "subscription_id", "cycle_index", "segment"} {
		require.False(t, relationColumnExists(t, db, "orders", col),
			"0023 的 down 必须删掉 orders.%s", col)
	}
	after0023, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0022.Static, after0023.Static,
		"0023 的 down 必须把 catalog 逐字节复原到 at0022")

	// 反面（−1）：再回滚 0022（纯 expand：只删它自己建的那条 temp_balances 部分索引）——
	// 形状**逐字节**回到 at0021（down 只 DROP INDEX，不重建列 ⇒ attnum 不漂移）。
	rolled22, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled22.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(22), rolled22.Rolled[0].Version, "回滚的是最新版本（0022）")
	var grantIndexGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'tempbalance_active_grant')`).
		Scan(&grantIndexGone))
	require.True(t, grantIndexGone, "0022 的 down 必须删掉 tempbalance_active_grant")
	after0022, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0021.Static, after0022.Static,
		"0022 的 down 必须把 catalog 逐字节复原到 at0021")

	// 反面（0）：再回滚 0021（纯 expand：只删自己建的那张分区父表与两个索引）——形状
	// **逐字节**回到 at0020（down 只 DROP TABLE/DROP INDEX，不重建列 ⇒ attnum 不漂移）。
	rolled21, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled21.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(21), rolled21.Rolled[0].Version, "回滚的是最新版本（0021）")
	require.False(t, relationExists(t, db, "usage_org_group_hourly"),
		"0021 的 down 必须删掉 usage_org_group_hourly")
	for _, idx := range []string{
		"org_balance_logs_org_id", "org_audit_log_org_id",
	} {
		var stillThere bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`,
			idx).Scan(&stillThere), "0021 down 后索引 %s 不得还在", idx)
		require.False(t, stillThere, "0021 的 down 必须删掉 %s", idx)
	}
	after0021, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0020.Static, after0021.Static,
		"0021 的 down 必须把 catalog 逐字节复原到 at0020")

	// 反面（1）：再回滚 0020（纯 expand：只删自己建的两表）——形状**逐字节**回到 at0019
	// （down 只 DROP 表，索引/序列随表消失，既有对象一个都不动、attnum 不漂移）。
	rolled20, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled20.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(20), rolled20.Rolled[0].Version, "回滚的是最新版本（0020）")
	for _, table := range []string{"org_audit_log", "org_invites"} {
		require.False(t, relationExists(t, db, table), "0020 的 down 必须删掉 %s", table)
	}
	after0020, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0019.Static, after0020.Static,
		"0020 的 down 必须把 catalog 逐字节复原到 at0019")

	// 反面（2）：再回滚 0019（纯 expand：只删自己建的两表/四列/部分索引）——它是
	// **唯一**不能用逐字节比的一步：0019 的 VALIDATE 没有逆操作（down 不改回 NOT VALID，
	// 见 0019 down 文件头），所以 catalog 与 at0018 的差异恰是那条 CHECK 的
	// `validated=true`。判据 = 剥掉 validated= 位之后按行集合相等。
	rolled19, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled19.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(19), rolled19.Rolled[0].Version, "回滚的是最新版本（0019）")
	for _, table := range []string{"org_balance_logs", "org_wallets"} {
		require.False(t, relationExists(t, db, table), "0019 的 down 必须删掉 %s", table)
	}
	require.False(t, relationColumnExists(t, db, "org_members", "use_org_balance"),
		"0019 的 down 必须删掉 org_members 的四个资金列")
	var orgLaneIndexGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM pg_indexes
		                     WHERE schemaname = 'public' AND indexname = 'usagelog_org_unbilled_id')`).
		Scan(&orgLaneIndexGone))
	require.True(t, orgLaneIndexGone, "0019 的 down 必须删掉组织车道部分索引")
	after0019, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringConstraintValidation(t, at0018, after0019,
		"0019 的 down 必须把 catalog 复原到 at0018（VALIDATE 不可逆 ⇒ 只忽略 validated= 位）")

	// 反面（3）：再回滚 0018（纯 expand，只删 usage_logs 表尾两列 + 那条 CHECK）——
	// 形状**逐字节**回到 at0017：down 只 DROP COLUMN、不重建列 ⇒
	// 剩余对象 attnum 不漂移（catalog 指纹含 attnum，这里可以且应当逐字节比）。
	rolled18, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled18.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(18), rolled18.Rolled[0].Version, "回滚的是最新版本（0018）")
	require.False(t, relationColumnExists(t, db, "usage_logs", "payer_kind"),
		"0018 的 down 必须删掉 usage_logs.payer_kind")
	require.False(t, relationColumnExists(t, db, "usage_logs", "payer_id"),
		"0018 的 down 必须删掉 usage_logs.payer_id")
	var payerCheckGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'usage_logs_payer_check')`).
		Scan(&payerCheckGone))
	require.True(t, payerCheckGone, "0018 的 down 必须让 usage_logs_payer_check 随列一起消失")
	after0018, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0017.Static, after0018.Static,
		"0018 的 down 必须把 catalog 逐字节复原到 at0017")

	// 反面（4）：再回滚 0017（纯 expand，只建组织政策轴三表）——形状**逐字节**回到
	// at0016：down 只 DROP 表（连同它们的索引/约束/identity 序列一起消失），
	// 既有对象一个都不动、attnum 不漂移 ⇒ 这里可以且应当逐字节比。
	rolled17, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled17.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(17), rolled17.Rolled[0].Version, "回滚的是最新版本（0017）")
	for _, table := range []string{"org_group_assignments", "org_members", "organizations"} {
		require.False(t, relationExists(t, db, table), "0017 的 down 必须删掉 %s", table)
	}
	after0017, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0016.Static, after0017.Static,
		"0017 的 down 必须把 catalog 逐字节复原到 at0016")

	// 反面（5）：再回滚 0016（纯数据）——形状**逐字节**不变（单位往返的数据证据在
	// money_unit_scale_pg_test.go，这里只钉「它不改 schema」这条不变式）。
	rolled16, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled16.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(16), rolled16.Rolled[0].Version, "回滚的是最新版本（0016）")
	after0016, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0016.Static, after0016.Static, "0016 的 down 不改形状（纯数据迁移）")

	// 反面（6）：再回滚 0015（0014 之后的纯 expand，只删 usage_logs 表尾两列）——形状
	// **逐字节**回到 at0014：down 只 DROP COLUMN、不重建列，剩余列的 attnum 与 at0014
	// 完全一致（catalog 指纹含 attnum，所以这里可以且应当逐字节比）。
	rolled15, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled15.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(15), rolled15.Rolled[0].Version, "回滚的是最新版本（0015）")
	require.False(t, relationColumnExists(t, db, "usage_logs", "cache_creation_1h_tokens"),
		"0015 的 down 必须删掉 usage_logs.cache_creation_1h_tokens")
	require.False(t, relationColumnExists(t, db, "usage_logs", "price_cache_creation_1h_millis"),
		"0015 的 down 必须删掉 usage_logs.price_cache_creation_1h_millis")
	after0015, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0014.Static, after0015.Static,
		"0015 的 down 必须把 catalog 逐字节复原到 at0014")

	// 反面（7）：再回滚 0014（只删 price_entries 的 1h 价列），形状逐字节回到
	// atHead13（= 0013 快照）。
	rolled14, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled14.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(14), rolled14.Rolled[0].Version, "回滚的是最新版本（0014）")
	require.False(t, relationColumnExists(t, db, "price_entries", "cache_write_1h_per_m"),
		"0014 的 down 必须删掉 price_entries.cache_write_1h_per_m")
	after0014, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atHead13.Static, after0014.Static,
		"0014 的 down 必须把 catalog 逐字节复原到 atHead13")
	require.Equal(t, want0013.Static, after0014.Static,
		"0014 的 down 之后必须与 0013 冻结快照逐字节相等")

	// 为什么 down 链里从 0013 往下的六步**不能**逐字节比：ADD COLUMN 只能追加，
	// degraded_threshold / labels / group_id / outcome / reason 回滚后必然拿到新 attnum，
	// 而 catalog 指纹刻意含 attnum、行序也由含 attnum 的整行文本决定（catalog.go 的
	// Static）⇒ 只有「剥 |attnum=N 后按行集合比」是成立的判据。

	// 反面（8）：再回滚 0013（contract 的逆操作），阈值列与双向 CHECK 回来。
	//
	// down 的判定值只能从**当前** labels 反推（up 的 DROP COLUMN 已经丢掉了历史值）：
	// answer 行取 `probe.quality.when.min_consecutive_answer_failures`、非 answer 行 0、
	// answer 行没有种子 label 时回落列 DEFAULT 3。
	rolled13, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled13.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(13), rolled13.Rolled[0].Version, "回滚的是最新版本（0013）")
	require.True(t, relationColumnExists(t, db, "probe_rules", "degraded_threshold"),
		"0013 的 down 必须还原 probe_rules.degraded_threshold")
	var backDefault string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT column_default FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'probe_rules' AND column_name = 'degraded_threshold'`).
		Scan(&backDefault))
	require.Equal(t, "3", backDefault, "down 重建的列定义必须与 0010 逐字一致（DEFAULT 3）")
	var backSeeded, backLatency int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT degraded_threshold FROM public.probe_rules WHERE name = 'labels-seed-answer'`).Scan(&backSeeded))
	require.Equal(t, 5, backSeeded,
		"0013 的 down 必须把种子 label 的阈值搬回列（down 不还原历史值，只从当前 labels 反推）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT degraded_threshold FROM public.probe_rules WHERE name = 'threshold-latency-zero'`).Scan(&backLatency))
	require.Zero(t, backLatency, "非 answer 行必须回填成 0（否则 0010 的双向 CHECK 会拒绝整条 down）")
	// 双向 CHECK 真的回来了：answer + 0 必须被拒（否则 down 只还原了列、没还原约束）。
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold)
		 VALUES (0, 'after-down13-answer-zero', 'm', 'p', 60, 'answer', 0)`)
	require.Error(t, err, "0013 的 down 必须重建 0010 的双向 CHECK")
	require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk")
	after0013, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, atExpand12, after0013,
		"0013 的 down 必须把形状归一化后复原到 atExpand12")

	// 反面（9）：再回滚 0012（纯 expand 的逆序拆除），labels 列与 shape CHECK 消失，
	// 形状归一化后回到 **0011 冻结快照**（0011 没有运行期捕获点：本库从 12 回滚下来，
	// degraded_threshold 已在 0013 的 down 里拿到新 attnum，所以仍然只能按行集合比）。
	rolled12, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled12.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(12), rolled12.Rolled[0].Version, "回滚的是最新版本（0012）")
	require.False(t, relationColumnExists(t, db, "probe_rules", "labels"),
		"0012 的 down 必须删掉 probe_rules.labels")
	var labelsChkGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'probe_rules_labels_shape_chk')`).
		Scan(&labelsChkGone))
	require.True(t, labelsChkGone, "0012 的 down 必须删掉 probe_rules_labels_shape_chk")
	require.True(t, relationColumnExists(t, db, "probe_rules", "degraded_threshold"),
		"0012 的 down 不得连带删 0013 的 down 刚还原的列")
	frozen0011Down, err := Snapshot("0011")
	require.NoError(t, err)
	after0012, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, frozen0011Down, after0012,
		"0012 的 down 必须把形状归一化后复原到 0011 冻结快照")

	// 反面（10）：再回滚 0011（contract 的逆操作），三列与旧部分索引回来，形状必须
	// **归一化后**回到本次升级中途捕获的 atExpand10（见上面那段「为什么不能逐字节比」）。
	rolled11, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled11.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(11), rolled11.Rolled[0].Version, "回滚的是最新版本（0011）")
	require.True(t, relationColumnExists(t, db, "probe_rules", "group_id"),
		"0011 的 down 必须还原 probe_rules.group_id")
	require.True(t, relationColumnExists(t, db, "probe_rule_state", "outcome"),
		"0011 的 down 必须还原 probe_rule_state.outcome")
	require.True(t, relationColumnExists(t, db, "probe_rule_state", "reason"),
		"0011 的 down 必须还原 probe_rule_state.reason")
	var degradedIndexBack bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes
		                 WHERE schemaname = 'public' AND indexname = 'probe_rule_state_degraded')`).
		Scan(&degradedIndexBack))
	require.True(t, degradedIndexBack, "0011 的 down 必须重建 probe_rule_state_degraded")
	after0011, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, atExpand10, after0011,
		"0011 的 down 必须把形状归一化后复原到 atExpand10")

	// 反面（11）：再回滚 0010（只删阈值列与它的 CHECK），形状归一化后回到 0009 冻结快照。
	rolled10, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled10.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(10), rolled10.Rolled[0].Version, "回滚的是最新版本（0010）")
	require.False(t, relationColumnExists(t, db, "probe_rules", "degraded_threshold"),
		"0010 的 down 必须删掉 probe_rules.degraded_threshold")
	frozen0009, err := Snapshot("0009")
	require.NoError(t, err)
	after0010, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, frozen0009, after0010,
		"0010 的 down 必须把形状归一化后复原到 0009 冻结快照")

	// 反面（12）：再回滚 0009（它只删自己的两张表），catalog 形状**归一化**后回到 0008
	// 冻结快照（与上面 0009 的断言同口径：attnum 漂移已从 0011 的 down 带下来），
	// 0008/0007/0006/0005/0004 的对象都还在。
	rolled9, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled9.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(9), rolled9.Rolled[0].Version, "回滚的是最新版本（0009）")
	require.False(t, relationExists(t, db, "group_price_overrides"), "0009 的 down 必须删掉 group_price_overrides")
	require.False(t, relationExists(t, db, "group_price_override_rules"), "0009 的 down 必须删掉 group_price_override_rules")
	require.True(t, relationExists(t, db, "probe_rules"), "0009 的 down 不得连带删 0007/0008 的对象")
	require.True(t, relationExists(t, db, "account_conditions"), "0009 的 down 不得连带删 0008 的对象")
	frozen0008, err := Snapshot("0008")
	require.NoError(t, err)
	after0009, err := Inspect(ctx, db)
	require.NoError(t, err)
	// ⚠ 这里**不能**逐字节比：本库的 down 链已经走过 0011 的 down，而它把
	// group_id/outcome/reason 重新加在**尾部**（attnum 18/19/18），0008 冻结快照里
	// 它们是 4/5/6。⇒ 0008/0007 两段必须归一化（剥 |attnum=N 后按行集合），0006 及
	// 以下才恢复逐字节（那时两张 probe 表已被 0007 的 down 删掉，attnum 漂移随之消失）。
	requireSameShapeIgnoringAttnum(t, frozen0008, after0009,
		"0009 的 down 必须把形状归一化后复原到 0008 冻结快照")

	// 反面（13）：再回滚 0008（它只删自己加的表/列/约束/索引），catalog 形状**归一化**
	// 后回到 0007 冻结快照（同上：attnum 漂移），0007/0006/0005/0004 的对象都还在。
	rolled8, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled8.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(8), rolled8.Rolled[0].Version, "回滚的是最新版本（0008）")
	require.False(t, relationExists(t, db, "account_conditions"), "0008 的 down 必须删掉 account_conditions")
	var targetsGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM information_schema.columns
		                     WHERE table_schema = 'public' AND table_name = 'probe_rules'
		                       AND column_name = 'targets')`).Scan(&targetsGone))
	require.True(t, targetsGone, "probe_rules.targets 必须消失（0008 的 down）")
	var probedGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM information_schema.columns
		                     WHERE table_schema = 'public' AND table_name = 'probe_rule_state'
		                       AND column_name = 'probed_at')`).Scan(&probedGone))
	require.True(t, probedGone, "probe_rule_state.probed_at 必须消失（0008 的 down）")
	require.True(t, relationExists(t, db, "probe_rules"), "0008 的 down 不得连带删 0007 的表")
	require.True(t, relationExists(t, db, "probe_rule_state"), "0008 的 down 不得连带删 0007 的表")
	frozen0007, err := Snapshot("0007")
	require.NoError(t, err)
	after0008, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, frozen0007, after0008,
		"0008 的 down 必须把形状归一化后复原到 0007 冻结快照")

	// 反面（14）：再回滚 0007（它只删自己的两张表），catalog 逐字节回到 0006 快照，
	// 0006/0005/0004 的对象都还在。
	rolled7, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled7.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(7), rolled7.Rolled[0].Version, "回滚的是最新版本（0007）")
	require.False(t, relationExists(t, db, "probe_rules"), "0007 的 down 必须删掉 probe_rules")
	require.False(t, relationExists(t, db, "probe_rule_state"), "0007 的 down 必须删掉 probe_rule_state")
	require.True(t, relationExists(t, db, "attempt_logs"), "0007 的 down 不得连带删 0003 的对象")
	frozen0006, err := Snapshot("0006")
	require.NoError(t, err)
	after0007, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, frozen0006.Static, after0007.Static,
		"0007 的 down 必须把 catalog 逐字节复原到 0006 冻结快照")

	// 反面（15）：再 down 一步回滚 0006，service_tier_force 列消失、0005/0004 的
	// 列仍在。
	rolled, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(6), rolled.Rolled[0].Version, "回滚的是最新版本（0006）")
	var forceGone, epochKept, patchKept bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM information_schema.columns
		                     WHERE table_schema = 'public' AND table_name = 'groups'
		                       AND column_name = 'service_tier_force')`).Scan(&forceGone))
	require.True(t, forceGone, "groups.service_tier_force 必须消失（0006 的 down）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                 WHERE table_schema = 'public' AND table_name = 'accounts'
		                   AND column_name = 'failure_epoch')`).Scan(&epochKept))
	require.True(t, epochKept, "0006 的 down 不得连带删 0005 的列")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                 WHERE table_schema = 'public' AND table_name = 'template_exts'
		                   AND column_name = 'request_patch')`).Scan(&patchKept))
	require.True(t, patchKept, "0006 的 down 不得连带删 0004 的列")
	frozen0005, err := Snapshot("0005")
	require.NoError(t, err)
	after0006, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, frozen0005.Static, after0006.Static,
		"0006 的 down 必须把 catalog 逐字节复原到 0005 冻结快照")

	// 反面（16）：再 down 一步回滚 0005，failure_epoch 消失、0004 的列仍在，
	// catalog 逐字节回到 0004 冻结快照。
	rolled5, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled5.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(5), rolled5.Rolled[0].Version, "回滚的是 0005")
	var epochGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM information_schema.columns
		                     WHERE table_schema = 'public' AND table_name = 'accounts'
		                       AND column_name = 'failure_epoch')`).Scan(&epochGone))
	require.True(t, epochGone, "accounts.failure_epoch 必须消失（0005 的 down）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                 WHERE table_schema = 'public' AND table_name = 'template_exts'
		                   AND column_name = 'request_patch')`).Scan(&patchKept))
	require.True(t, patchKept, "0005 的 down 不得连带删 0004 的列")
	require.True(t, relationExists(t, db, "attempt_logs"), "0005 的 down 不得连带删 0003 的对象")
	frozen0004, err := Snapshot("0004")
	require.NoError(t, err)
	after0005, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, frozen0004.Static, after0005.Static,
		"0005 的 down 必须把 catalog 逐字节复原到 0004 冻结快照")

	// 反面（17）：再 down 一步回滚 0004，request_patch 消失，catalog 逐字节回到
	// 0003 冻结快照。
	rolled4, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled4.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(4), rolled4.Rolled[0].Version, "回滚的是 0004")
	frozen0003, err = Snapshot("0003")
	require.NoError(t, err)
	after0004, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, frozen0003.Static, after0004.Static,
		"0004 的 down 必须把 catalog 逐字节复原到 0003 冻结快照")

	// 反面（18）：再 down 一步回滚 0003，全对象消失，catalog 逐字节回到 0002 快照。
	rolled3, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled3.Rolled, 1, "down 是单步的")
	require.Equal(t, attemptLogMigrationVersion, rolled3.Rolled[0].Version, "回滚的是 0003")
	require.False(t, relationExists(t, db, "attempt_logs"), "父表必须消失")
	require.False(t, relationExists(t, db, "attempt_logs_id_seq"), "序列必须消失（OWNED BY 级联 + 显式 DROP）")
	var ordinalGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM information_schema.columns
		                     WHERE table_schema = 'public' AND table_name = 'err_logs'
		                       AND column_name = 'attempt_ordinal')`).Scan(&ordinalGone))
	require.True(t, ordinalGone, "err_logs.attempt_ordinal 必须消失")

	after, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, base.Static, after.Static, "0003 的 down 必须把 catalog 逐字节复原到 0002 快照")
}

// attnumRE 匹配 catalog 行里的列位置字段（`|attnum=N`）。
var attnumRE = regexp.MustCompile(`\|attnum=\d+`)

// indkeyRE 匹配索引行里的**列位置向量**（`|indkey=22 6 19`，元素是 attnum，表达式为 0）。
var indkeyRE = regexp.MustCompile(`\|indkey=[\d ]+`)

// stripAttnum 去掉 catalog 行里的 `|attnum=N` 与索引行的 `|indkey=…`（**只**供
// 「形状归一化后比较」使用）。
//
// 为什么需要它：PG 的 ADD COLUMN 只能追加，down 重建的列必然拿到新 attnum；而
// catalog 指纹刻意含 attnum（catalog.go 的 Static）且行序由含 attnum 的整行文本
// 决定。⇒ 跨「删列 + 重建列」的 down 只能做**按行集合**的比较，不能比 Static 字符串。
//
// 为什么 `indkey` 也要归一化：它是同一类「列位置」数据——0023 给既有表 orders 加列
// **并**建索引（`orders_kind_status_created_at` 覆盖 kind/status/created_at），
// down 删列 + up 重加之后那些列的 attnum 变了 ⇒ 索引行的 indkey 跟着漂移。索引的
// 覆盖列仍由 `def=CREATE INDEX … (kind, status, created_at)` 用**列名**冻结，所以
// 抹掉 indkey 不会放过「索引挂错列」的错误。
func stripAttnum(m catalog.Manifest) catalog.Manifest {
	return catalog.Manifest{Static: indkeyRE.ReplaceAllString(
		attnumRE.ReplaceAllString(m.Static, ""), "")}
}

// constraintValidatedRE 匹配 catalog 行里的约束校验位字段（`|validated=true` / `|validated=false`）。
var constraintValidatedRE = regexp.MustCompile(`\|validated=(?:true|false)`)

// constraintNotValidRE 匹配 catalog 行里的 ` NOT VALID` 后缀（pg_get_constraintdef
// 对未校验约束会追加它）。
var constraintNotValidRE = regexp.MustCompile(` NOT VALID`)

// stripConstraintValidation 去掉 catalog 行里的 `|validated=…` 与 ` NOT VALID` 后缀。
//
// 为什么需要它：PG 的 `VALIDATE CONSTRAINT` **没有逆操作**（没有 un-validate），
// 0019 的 down 只删自己建的对象、刻意不改回 NOT VALID ⇒ down 之后的 catalog 与
// at0018 的差异恰是 `usage_logs_payer_check` 那一行的两个校验标记（validated 位与
// pg_get_constraintdef 的 NOT VALID 后缀）。这是**唯一**允许忽略这两个标记的比较点；
// 其它跨列重建的比较仍用 requireSameShapeIgnoringAttnum（attnum 漂移），更早的步骤
// 仍用逐字节相等。
func stripConstraintValidation(m catalog.Manifest) catalog.Manifest {
	out := constraintNotValidRE.ReplaceAllString(
		constraintValidatedRE.ReplaceAllString(m.Static, ""), "")
	return catalog.Manifest{Static: out}
}

// requireSameShapeIgnoringConstraintValidation 断言两份 catalog 剥掉 validated= 位
// 之后双向相等（行集合相等）。只供 0019 的 down 步使用。
func requireSameShapeIgnoringConstraintValidation(t *testing.T, want, got catalog.Manifest, why string) {
	t.Helper()
	w, g := stripConstraintValidation(want), stripConstraintValidation(got)
	require.Empty(t, catalog.Missing(w, g), "%s：缺对象 %v", why, catalog.Missing(w, g))
	require.Empty(t, catalog.Missing(g, w), "%s：多对象 %v", why, catalog.Missing(g, w))
}

// requireSameShapeIgnoringAttnum 断言两份 catalog 在剥掉 attnum 之后**双向**相等
// （catalog.Missing 两个方向都为空 = 行集合相等）。
//
// 它是 down 链里唯一允许用来比较「跨删列/重建列」的判据：0013 的 down 把
// `degraded_threshold`、0011 的 down 把 `group_id`/`outcome`/`reason` 重加在**表尾**，
// 那个 attnum 漂移一路带到 0008/0007，所以 **down 0013 / 0012 / 0011 / 0010 / 0009 /
// 0008 六步都走它**。0007 及更早的 down 只删尾部对象（attnum 不变），仍用
// `require.Equal(Static)` 的逐字节断言——那是更强的形式，别为了「统一」把那些步骤
// 也改成本函数。
func requireSameShapeIgnoringAttnum(t *testing.T, want, got catalog.Manifest, why string) {
	t.Helper()
	w, g := stripAttnum(want), stripAttnum(got)
	require.Empty(t, catalog.Missing(w, g), "%s：缺对象 %v", why, catalog.Missing(w, g))
	require.Empty(t, catalog.Missing(g, w), "%s：多对象 %v", why, catalog.Missing(g, w))
}

// containsString 是测试侧的小助手（避免为一行判断 import slices）。
func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// TestProbeObserverMigration 是 A3 的锚点：0008 的数据回填把既有的**单组选择器**
// （probe_rules.group_id）搬进 targets.groups；0008..0012 是 expand（group_id 物理列
// 保留，只是代码停止读写它），0011 的 contract 才真正删掉那一列。
//
// 为什么必须回填而不是「兼容读 group_id」：选择器是三维 AND/OR（维度间 AND、维度内
// OR），如果把 group_id 留成第二份真相，规则在「分组被软删」这一格上会同时被两种
// 语义解释一次——而软删那一格正是本规格要消灭的静默扩大探测范围。
//
// 构造方式：先升到 head，再逐步 down 到 0007，写入三条 0007 时代的规则（两条绑分组、一条全账号），
// 然后 up 到 **0010**——回填只在**这一刻**有机会发生，所以这条用例钉的就是
// 真实升级路径，而不是手工 UPDATE 出来的形状；最后一段再 up 到 head
// （0011…0029 一次应用），
// 证明两条 contract 之后 group_id 列
// **真的没了**（spec §8.3 第 10
// 行：这条断言从「必须保留」翻转成「必须不存在」），且 0012 的种子回填把 0010 的阈值
// 搬进了 labels。
func TestProbeObserverMigration(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	for _, step := range []struct {
		version int64
		why     string
	}{
		{29, "先回滚 0029（人工订单凭证）以离开 head"},
		{28, "再回滚 0028（账号重新接入）"},
		{27, "再回滚 0027（收银台截止时间）"},
		{26, "再回滚 0026（流式观测）"},
		{25, "再回滚 0025（账号出口与 BPS 凭据代际）"},
		{24, "再回滚 0024（契约步：orders 三条索引 + temp_balances 外键动作）"},
		{23, "再回滚 0023（订阅四表 + orders 四列）"},
		{22, "再回滚 0022（tempbalance_active_grant 部分索引）"},
		{21, "再回滚 0021（usage_org_group_hourly 分区父表 + 两个索引）"},
		{20, "再回滚 0020（组织邀请/审计两表）"},
		{19, "再回滚 0019（组织资金面两表/四列/索引）"},
		{18, "再回滚 0018（usage_logs 付款主体两列）"},
		{17, "再回滚 0017（组织政策轴三表）"},
		{16, "再回滚 0016（纯数据）"},
		{15, "再回滚 0015"},
		{14, "再回滚 0014（price_entries 的 1h 价列是本规格的新列，0007 形状里没有它）"},
		{13, "再回滚 0013（contract）"},
		{12, "再回滚 0012（labels 是本规格的新列，0007 形状里没有它）"},
		{11, "再回滚 0011"},
		{10, "再回滚 0010"},
		{9, "再回滚 0009"},
		{8, "再回滚 0008 以造出「升级前」的 0007 形状"},
	} {
		rolled, err := Down(ctx, db, DownOptions{AllowDestructive: true})
		require.NoError(t, err, step.why)
		require.Len(t, rolled.Rolled, 1, "down 是单步的")
		require.Equal(t, step.version, rolled.Rolled[0].Version, step.why)
	}

	execScript(t, db, `
INSERT INTO public.templates (name, base_url, credential_type, supported_formats, models, format_models, model_mapping, updated_at, created_at)
VALUES ('tpl', 'https://u/v1', 'api_key', '["openai-chat"]'::jsonb, '[]'::jsonb, '{}'::jsonb, '{}'::jsonb, now(), now());
INSERT INTO public."groups" (name, visibility, protocol_convert, created_at, updated_at)
VALUES ('g1', 'public', '{}'::jsonb, now(), now());
-- 升级前的两条规则：一条绑分组，一条全账号（group_id IS NULL）。
INSERT INTO public.probe_rules (owner_uid, name, group_id, model, prompt, expect_regex, interval_s, enabled, revision, created_at, updated_at)
VALUES (0, 'bound', 1, 'm', 'p', '', 60, true, 1, now(), now()),
       (0, 'all',   NULL, 'm', 'p', '', 60, true, 1, now(), now()),
       (7, 'supplier-bound', 1, 'm', 'p', '', 60, true, 1, now(), now());
`)

	_, err = Up(ctx, db, UpOptions{Target: 10})
	require.NoError(t, err, "0008..0010 必须能在既有数据上原地升级（回填 + CHECK 不拒绝存量行）")

	// 回填证据：绑分组的规则 targets.groups=[1]，全账号的规则仍是 {}。
	var boundTargets, allTargets, supplierTargets string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT targets::text FROM public.probe_rules WHERE name = 'bound'`).Scan(&boundTargets))
	require.JSONEq(t, `{"groups":[1]}`, boundTargets, "既有 group_id 必须回填成 targets.groups")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT targets::text FROM public.probe_rules WHERE name = 'all'`).Scan(&allTargets))
	require.JSONEq(t, `{}`, allTargets, "group_id IS NULL 的规则保持空选择器（= 该 owner 全部账号）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT targets::text FROM public.probe_rules WHERE name = 'supplier-bound'`).Scan(&supplierTargets))
	require.JSONEq(t, `{"groups":[1]}`, supplierTargets, "回填与 owner 无关（作用域在查询期叠加，不写进选择器）")

	// expand-only 证据：group_id 物理列仍在（代码不再写它，但列不删）。
	var groupID int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT group_id FROM public.probe_rules WHERE name = 'bound'`).Scan(&groupID))
	require.Equal(t, int64(1), groupID, "expand 段（0008..0010）必须保留 probe_rules.group_id；删除是 0011 的 contract 职责")

	// 语义参数默认值：存量行天然合法（answer / openai-chat / 无预算）。
	var format, kind string
	var budget int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT format, kind, latency_budget_ms FROM public.probe_rules WHERE name = 'bound'`).
		Scan(&format, &kind, &budget))
	require.Equal(t, "openai-chat", format)
	require.Equal(t, "answer", kind)
	require.Equal(t, 0, budget, "非 latency 规则的预算必须为 0（CHECK 双向等价）")

	// 形状 CHECK 真的生效：标量 groups 与超长数组都必须被拒（不是 500 兜底，是 400 的来源）。
	_, err = db.ExecContext(ctx,
		`UPDATE public.probe_rules SET targets = '{"groups":1}'::jsonb WHERE name = 'bound'`)
	require.Error(t, err, "targets.groups 必须是数组（标量必须被 CHECK 拒绝）")
	require.Contains(t, err.Error(), "probe_rules_targets_shape_chk")
	_, err = db.ExecContext(ctx,
		`UPDATE public.probe_rules SET targets = jsonb_build_object('groups', jsonb_build_array())
		  WHERE name = 'bound'`)
	require.NoError(t, err, "空维度（省略键）必须合法：空对象与空数组都等于「不设限」")
	// 阈值先归零，把「kind=latency 但 budget=0」这一条**单独**孤立出来：否则两条 CHECK
	// 同时被撞，PG 只报先求值的那一条，断言就变成在猜报错顺序。
	_, err = db.ExecContext(ctx,
		`UPDATE public.probe_rules SET kind = 'latency', degraded_threshold = 0 WHERE name = 'bound'`)
	require.Error(t, err, "kind=latency 必须伴随 latency_budget_ms > 0")
	require.Contains(t, err.Error(), "probe_rules_latency_budget_chk")
	_, err = db.ExecContext(ctx,
		`UPDATE public.probe_rules SET kind = 'latency', latency_budget_ms = 1500 WHERE name = 'bound'`)
	require.Error(t, err, "0010 之后 kind=latency 还必须把 degraded_threshold 归零（双向 CHECK）")
	require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk")
	_, err = db.ExecContext(ctx,
		`UPDATE public.probe_rules SET kind = 'latency', latency_budget_ms = 1500, degraded_threshold = 0
		  WHERE name = 'bound'`)
	require.NoError(t, err, "kind=latency + 预算 > 0 + 阈值 0 必须合法")

	// 回填幂等：再跑一次 0008 的 UPDATE（等价形态）不会改写已有选择器。
	execScript(t, db, `
UPDATE public.probe_rules
   SET targets = jsonb_build_object('groups', jsonb_build_array(group_id))
 WHERE group_id IS NOT NULL AND targets = '{}'::jsonb;
`)
	var after string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT targets::text FROM public.probe_rules WHERE name = 'bound'`).Scan(&after))
	require.JSONEq(t, `{"groups":[]}`, after, "回填只补仍为空的行：已有选择器不得被覆盖")

	// contract 段：升到 head（0011/0013 两条 contract + 0012/0014/0015/0016/0017/0018/
	// 0019/0020/0021/0022/0023 十一条 expand，一次 AllowContract 应用 11..23）之后 group_id 列
	// **必须不存在**（spec §8.3 第 10
	// 行）。这条断言原先写的是「必须保留」——expand-only 时代它是对的，contract 落地后
	// 它就是错的，翻转是有意的。
	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err, "0011..0023 必须能在既有数据上原地收缩/加列")
	var groupIDGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM information_schema.columns
		                    WHERE table_schema = 'public' AND table_name = 'probe_rules'
		                      AND column_name = 'group_id')`).Scan(&groupIDGone))
	require.True(t, groupIDGone, "0011 之后 probe_rules.group_id 必须不存在（清理已完成）")

	// 0012 的种子回填在**真实升级路径**上的证据：三条 0007 时代的 answer 规则在 0010 上
	// 拿到列默认 3，0012 把它翻译成 `probe.quality` 的 when。这条断言与
	// TestProbeLabelsBackfill 的分工：后者钉回填的**幂等键与边界**，这里只证明
	// 「存量行在升级路径上真的被翻译了」（0013 之后阈值列已删，labels 是唯一真值源）。
	var seeded string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT labels::text FROM public.probe_rules WHERE name = 'all'`).Scan(&seeded))
	require.JSONEq(t,
		`{"probe.quality":{"value":"degraded","when":{"min_consecutive_answer_failures":3}}}`,
		seeded, "0012 必须把存量 answer 行的阈值 3 翻译成种子 label")
	var thresholdGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM information_schema.columns
		                    WHERE table_schema = 'public' AND table_name = 'probe_rules'
		                      AND column_name = 'degraded_threshold')`).Scan(&thresholdGone))
	require.True(t, thresholdGone, "0013 之后 degraded_threshold 必须不存在（语义已在 labels 里）")
	var targetsKept string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT targets::text FROM public.probe_rules WHERE name = 'bound'`).Scan(&targetsKept))
	require.JSONEq(t, `{"groups":[]}`, targetsKept, "contract 只删 legacy 列，targets 必须原样保留")
}

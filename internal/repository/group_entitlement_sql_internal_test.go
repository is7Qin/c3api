// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// group_entitlement_sql.go 的两条门（spec group-entitlement §8 W3 / W7）：
//
//   - TestOrgGrantPredicateSingleSource：组织授予活性谓词**单一来源**（照
//     temp_balance_sql_internal_test.go 先例，两层）——① 运行期：单用户读面
//     `listOrgGrantsForUserSQL` 与全量折叠 `loadOrgGrantPairsSQL` 各自恰拼一次
//     `orgGrantActivePredicate`；② 源码 AST：本包非测试源码里含谓词片段的字符串
//     字面量必须恰好一条且等于 const（改回内联字面量必红）。
//   - TestPrivateGroupUngrantedAudit：发布前置只读审计 SQL（
//     `privateGroupUngrantedAuditSQL` 原样执行）的九类夹具逐列断言——covers
//     六谓词：k.deleted_at IS NULL / k.status='active' / g.deleted_at IS NULL /
//     g.visibility<>'public' / NOT EXISTS group_assignments / NOT EXISTS active
//     组织授予。
//   - TestPGLoadGroupPairs：包内装载 helper `loadGroupPairs` 的两面——① 失败
//     分支（已取消 ctx 的 query 失败 + 扫描类型不匹配的 Scan 失败）都带调用方
//     语义前缀 `load keys (<what>)` 且保留原错误链（`errors.Is` 可判）；② 组织
//     折叠行数 ∝ active 成员 × 组织授予数（200 × 5 = 1,000 行，与
//     `TestPGLoadKeysGroupEntitledCost` 的成本夹具同体量）。
//
// 本文件用内包 package repository：审计 SQL 是包内 const（不导出），内包测试
// 取不到外部测试 helper（newPGReposShared）也不能 blank-import pgrepo（import
// cycle）——照 attempt_chain_pg_test.go 的基座：CloneEmpty + 版本化迁移 +
// 分区 bootstrap（与生产 `-migrate up` 同形状）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// TestOrgGrantPredicateSingleSource 组织授予活性谓词单一来源（W3）。
func TestOrgGrantPredicateSingleSource(t *testing.T) {
	// ① 运行期：两形态（单用户读面 + 全量折叠）各拼一次同一个 const。
	require.Equal(t, 1, strings.Count(listOrgGrantsForUserSQL, orgGrantActivePredicate),
		"单用户读面（ListOrgGrantsForUser）必须拼 orgGrantActivePredicate（且只拼一次）")
	require.Equal(t, 1, strings.Count(loadOrgGrantPairsSQL, orgGrantActivePredicate),
		"全量折叠（loadOrgGrantPairsSQL）必须拼 orgGrantActivePredicate（且只拼一次）")

	// ② 源码 AST：含谓词片段的字面量只有 const 那一份。片段取谓词后半段
	// （o.status + g.deleted_at 的邻接形态）——审计 SQL 里两者分处不同子句，
	// 不会误命中；旧 org_repo.go 的内联 SQL 抄的就是这一整段（改回字面量必红）。
	const fragment = "o.status = 'active' AND g.deleted_at IS NULL"
	var hits []string
	for _, lit := range repoStringLiterals(t) {
		if strings.Contains(lit, fragment) {
			hits = append(hits, lit)
		}
	}
	require.Len(t, hits, 1,
		"包内非测试源码里含 %q 的字符串字面量必须恰好 1 条（= orgGrantActivePredicate 的定义，group_entitlement_sql.go）；多一条 = 又抄了一份谓词", fragment)
	require.Equal(t, orgGrantActivePredicate, hits[0],
		"唯一那份字面量必须就是 orgGrantActivePredicate（消费方只能引用 const，不得自带谓词文本）")
}

// openGroupEntitlementAuditDB 空库 clone + 版本化迁移（含 0017 手写组织三表）+
// 分区 bootstrap。审计 SQL 只读，不需要任何运行时服务。
func openGroupEntitlementAuditDB(t *testing.T) (*Repository, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	dsn := pgtest.CloneEmpty(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	_, err := migrate.Up(ctx, db, migrate.UpOptions{AllowContract: true})
	require.NoError(t, err)
	repos, err := NewWithoutMigrate(ctx, entsql.OpenDB(dialect.Postgres, db), pool)
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, repos.Partitions.EnsureAllTablePartitions(ctx, now, now.AddDate(0, 0, 1)))
	return repos, pool
}

// TestPrivateGroupUngrantedAudit 发布前置只读审计（W7）：九类夹具逐列断言。
func TestPrivateGroupUngrantedAudit(t *testing.T) {
	ctx := context.Background()
	_, pool := openGroupEntitlementAuditDB(t)

	execID := func(query string, args ...any) int64 {
		t.Helper()
		var id int64
		require.NoError(t, pool.QueryRow(ctx, query, args...).Scan(&id))
		return id
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, query, args...)
		require.NoError(t, err)
	}

	// 用户 u1..u9（每个类别一个用户：排序断言才有区分度）。
	const userSQL = `INSERT INTO public.users (email, password_hash, created_at, updated_at)
		VALUES ($1, 'x', now(), now()) RETURNING id`
	users := make([]int64, 10)
	for i := 1; i <= 9; i++ {
		users[i] = execID(userSQL, "audit-u"+string(rune('0'+i))+"@example.com")
	}
	// 组：1 个 public + 8 个 private（每类一个）。
	const groupSQL = `INSERT INTO public."groups" (name, visibility, protocol_convert, created_at, updated_at)
		VALUES ($1, $2, '[]'::jsonb, now(), now()) RETURNING id`
	gPub := execID(groupSQL, "audit-pub", "public")          // 类别 6：public（排除）
	g1 := execID(groupSQL, "audit-priv-none", "private")     // 类别 1：无授予（返回）
	g2 := execID(groupSQL, "audit-priv-direct", "private")   // 类别 2：直接授予（排除）
	g3 := execID(groupSQL, "audit-priv-org", "private")      // 类别 3：active 组织授予（排除）
	g4 := execID(groupSQL, "audit-priv-org-off", "private")  // 类别 4：组织 disabled（返回）
	g5 := execID(groupSQL, "audit-priv-org-rem", "private")  // 类别 5：成员非 active（返回）
	g7 := execID(groupSQL, "audit-priv-soft", "private")     // 类别 7：软删组（排除）
	g8 := execID(groupSQL, "audit-priv-key-off", "private")  // 类别 8：disabled key（排除）
	g9 := execID(groupSQL, "audit-priv-key-soft", "private") // 类别 9：软删 key（排除）

	// 组织三套：orgActive（u3 active 成员 + g3 授予）；orgDisabled（u4 active
	// 成员 + g4 授予，组织停用）；orgRemoved（u5 removed 成员 + g5 授予）。
	const orgSQL = `INSERT INTO public.organizations (name, status, created_by)
		VALUES ($1, $2, $3) RETURNING id`
	orgActive := execID(orgSQL, "audit-org-active", "active", users[1])
	orgDisabled := execID(orgSQL, "audit-org-disabled", "disabled", users[1])
	orgRemoved := execID(orgSQL, "audit-org-removed", "active", users[1])
	const memberSQL = `INSERT INTO public.org_members (org_id, user_id, role, status)
		VALUES ($1, $2, 'member', $3)`
	exec(memberSQL, orgActive, users[3], "active")
	exec(memberSQL, orgDisabled, users[4], "active")
	exec(memberSQL, orgRemoved, users[5], "removed")
	const orgGrantSQL = `INSERT INTO public.org_group_assignments (org_id, group_id) VALUES ($1, $2)`
	exec(orgGrantSQL, orgActive, g3)
	exec(orgGrantSQL, orgDisabled, g4)
	exec(orgGrantSQL, orgRemoved, g5)
	// 类别 2：直接授予 u2 → g2。
	exec(`INSERT INTO public.group_assignments (group_id, user_id, created_at) VALUES ($1, $2, now())`, g2, users[2])

	// key 按**逆序**建（k9 先、k1 后）：id 序与 user_id 序相反 ⇒ 排序断言才真的
	// 钉住 `ORDER BY k.user_id, k.id`（只按 id 排会给出不同的序列）。
	const keySQL = `INSERT INTO public."keys"
		(user_id, group_id, name, key_raw, status, updated_at, created_at)
		VALUES ($1, $2, $3, $4, $5, now(), now()) RETURNING id`
	k9 := execID(keySQL, users[9], g9, "audit-key-9", "ck-audit-9", "active")
	exec(`UPDATE public."keys" SET deleted_at = now() WHERE id = $1`, k9)
	k8 := execID(keySQL, users[8], g8, "audit-key-8", "ck-audit-8", "disabled")
	k7 := execID(keySQL, users[7], g7, "audit-key-7", "ck-audit-7", "active")
	k6 := execID(keySQL, users[6], gPub, "audit-key-6", "ck-audit-6", "active")
	k5 := execID(keySQL, users[5], g5, "audit-key-5", "ck-audit-5", "active")
	k4 := execID(keySQL, users[4], g4, "audit-key-4", "ck-audit-4", "active")
	k3 := execID(keySQL, users[3], g3, "audit-key-3", "ck-audit-3", "active")
	k2 := execID(keySQL, users[2], g2, "audit-key-2", "ck-audit-2", "active")
	k1 := execID(keySQL, users[1], g1, "audit-key-1", "ck-audit-1", "active")
	// 类别 7：组软删（key 仍 active，但组已删 ⇒ 排除）。
	exec(`UPDATE public."groups" SET deleted_at = now() WHERE id = $1`, g7)

	// 审计 SQL 原样执行（无参数、只读）。
	rows, err := pool.Query(ctx, privateGroupUngrantedAuditSQL)
	require.NoError(t, err)
	defer rows.Close()
	type auditRow struct {
		KeyID     int64
		UserID    int64
		GroupID   int64
		GroupName string
		KeyName   string
	}
	var got []auditRow
	for rows.Next() {
		var r auditRow
		require.NoError(t, rows.Scan(&r.KeyID, &r.UserID, &r.GroupID, &r.GroupName, &r.KeyName))
		got = append(got, r)
	}
	require.NoError(t, rows.Err())

	// 期望行 = 类别 1（无授予）+ 类别 4（组织 disabled）+ 类别 5（成员非 active）；
	// 按 user_id, id 排序。其余六类（直接授予/active 组织授予/public/软删组/
	// disabled key/软删 key）逐条被谓词排除。
	want := []auditRow{
		{KeyID: k1, UserID: users[1], GroupID: g1, GroupName: "audit-priv-none", KeyName: "audit-key-1"},
		{KeyID: k4, UserID: users[4], GroupID: g4, GroupName: "audit-priv-org-off", KeyName: "audit-key-4"},
		{KeyID: k5, UserID: users[5], GroupID: g5, GroupName: "audit-priv-org-rem", KeyName: "audit-key-5"},
	}
	require.Equal(t, want, got, "审计结果必须恰好是三类无授权私有组 key，且列值/排序逐列一致")
	// 明确点名被排除的 key（防「全按空返回也绿」的假象）。
	excluded := map[int64]bool{k2: true, k3: true, k6: true, k7: true, k8: true, k9: true}
	for _, r := range got {
		require.False(t, excluded[r.KeyID], "被六谓词排除的 key %d 不得出现在审计结果里", r.KeyID)
	}
}

// loadGroupPairs 失败分支：三处错误出口（Query / Scan / rows.Err）都包
// `load keys (<what>)` 前缀并 `%w` 保留原错误链——LoadKeys 把这个 error 原样
// 上抛，`Auth.Reload` 据此保留旧快照（fail-safe）。`rows.Err` 与 `Scan` 是同一层
// 包装（同一条 `fmt.Errorf("load keys (%s): %w", what, err)`），故用已取消 ctx
// 覆盖 Query 出口、用类型不匹配的结果集覆盖 Scan 出口。
func TestPGLoadGroupPairs(t *testing.T) {
	repos, pool := openGroupEntitlementAuditDB(t)
	ctx := context.Background()

	t.Run("failure_branches_keep_prefix_and_cause", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		cancel()
		// 两条生产查询常量（LoadKeys 依次调用的那两条）在已取消 ctx 下都必须
		// 沿错误链可判 context.Canceled，且带各自 what 前缀。
		for _, tc := range []struct {
			name  string
			query string
			what  string
		}{
			{"direct grants", loadDirectGrantPairsSQL, "direct grants"},
			{"org grants", loadOrgGrantPairsSQL, "org grants"},
		} {
			pairs, err := repos.Keys.loadGroupPairs(cctx, tc.query, tc.what)
			require.Nil(t, pairs, "%s：失败不得返回半份集合", tc.name)
			require.ErrorIs(t, err, context.Canceled, "%s：ctx 取消必须保留原错误链", tc.name)
			require.Contains(t, err.Error(), "load keys ("+tc.what+")", "%s：必须带调用方语义前缀", tc.name)
		}

		// Scan 出口：列类型与 (user_id, group_id) bigint 不匹配 ⇒ rows.Scan 失败。
		pairs, err := repos.Keys.loadGroupPairs(ctx,
			`SELECT 'not-a-bigint'::text, 'also-not-a-bigint'::text`, "scan probe")
		require.Nil(t, pairs, "Scan 失败不得返回半份集合")
		require.Error(t, err)
		require.Contains(t, err.Error(), "load keys (scan probe)", "Scan 失败同样带调用方语义前缀")
	})

	t.Run("org_fold_rows_scale_with_members_x_grants", func(t *testing.T) {
		// 1 个 active 组织 + 200 个 active 成员 × 5 个组织授予组 ⇒ 折叠恰 1,000
		// 行（行数 ∝ active 成员 × 组织授予数，不是 N+1、不随 key 数增长）。
		var ownerID int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO public.users
			(email, password_hash, created_at, updated_at)
			VALUES ('fold-owner@example.com', 'x', now(), now()) RETURNING id`).Scan(&ownerID))
		var orgID int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO public.organizations (name, "status", created_by)
			VALUES ('fold-org', 'active', $1) RETURNING id`, ownerID).Scan(&orgID))
		// 所有者只作为 created_by（本用例只要 active 成员行——owner 不写
		// org_members，active 成员恰 200 个 ⇒ 折叠恰 200 × 5 = 1,000 行）。
		_, err := pool.Exec(ctx, `INSERT INTO public.users
			(email, password_hash, created_at, updated_at)
			SELECT 'fold-u-' || i || '@example.com', 'x', now(), now() FROM generate_series(1, 200) AS i`)
		require.NoError(t, err)
		tag, err := pool.Exec(ctx, `INSERT INTO public.org_members (org_id, user_id, role, "status")
			SELECT $1, usr.id, 'member', 'active' FROM public.users usr WHERE usr.email LIKE 'fold-u-%'`, orgID)
		require.NoError(t, err)
		require.Equal(t, int64(200), tag.RowsAffected(), "夹具：200 个 active 组织成员")
		_, err = pool.Exec(ctx, `INSERT INTO public."groups" (name, visibility, protocol_convert, created_at, updated_at)
			SELECT 'fold-g-' || i, 'private', '[]'::jsonb, now(), now() FROM generate_series(1, 5) AS i`)
		require.NoError(t, err)
		tag, err = pool.Exec(ctx, `INSERT INTO public.org_group_assignments (org_id, group_id)
			SELECT $1, g.id FROM public."groups" g WHERE g.name LIKE 'fold-g-%'`, orgID)
		require.NoError(t, err)
		require.Equal(t, int64(5), tag.RowsAffected(), "夹具：5 个组织授予组")

		folded, err := repos.Keys.loadGroupPairs(ctx, loadOrgGrantPairsSQL, "org grants")
		require.NoError(t, err)
		require.Len(t, folded, 1000, "组织折叠行数 = active 成员 × 组织授予数（200 × 5）")
		// 每一行都必须是 (active 成员, 组织授予组) 的一对——集合大小相等且不含
		// 非成员 user（防止「行数对、内容错」）。
		var memberIDs, groupIDs []int64
		rows, err := pool.Query(ctx, `SELECT user_id FROM public.org_members WHERE org_id = $1 AND "status" = 'active'`, orgID)
		require.NoError(t, err)
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			memberIDs = append(memberIDs, id)
		}
		require.NoError(t, rows.Err())
		rows.Close()
		require.Len(t, memberIDs, 200, "夹具：200 个 active 成员")
		rows, err = pool.Query(ctx, `SELECT group_id FROM public.org_group_assignments WHERE org_id = $1`, orgID)
		require.NoError(t, err)
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			groupIDs = append(groupIDs, id)
		}
		require.NoError(t, rows.Err())
		rows.Close()
		require.Len(t, groupIDs, 5)
		for _, uid := range memberIDs {
			for _, gid := range groupIDs {
				_, ok := folded[[2]int64{uid, gid}]
				require.True(t, ok, "折叠集合缺 (user=%d, group=%d)", uid, gid)
			}
		}
	})
}

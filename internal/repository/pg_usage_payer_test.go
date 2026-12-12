// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// usage_logs 付款主体契约（spec 2026-12-12-org-shared-balance §4.3/§5/K2，P2）的
// 真库证据：
//   - 出生写面：InsertBatch 只落**调用方给的值**（本测试不盖章 ⇒ 两列 NULL；生产
//     出生盖章在 proxy.logWithCtx：rm.payerID>0 才非 nil），ent 读面（SELECT 展开
//     全部 schema 列）可用 ⇒ 列存在性由 head=17 保证；
//   - 写面接线缝：值一旦非 nil 就真的落列（P3 只改取值来源、不改 SQL 面），0017 的
//     CHECK 对新行生效（只 kind 不 id / 越域值 ⇒ 23514）；
//   - 自举组：bootstrap（含 DROP SCHEMA 重建）必须产出这两列，否则自举库 **读面**
//     42703（ent SELECT 展开全列；写面 SetNillable(nil) 是 no-op，不触发写面报错；同
//     0015 判例）；
//   - 车道互斥门（spec §4.6 测试项 2）：P2 阶段 org 行恒不存在（写面产不出来），
//     手工直插 `payer_kind='org'` 行 —— 两条用户车道都不许取它（正面白名单），
//     零价扫只按 cost 过滤（cost>0 的 org 行不碰）。
//
// 基座约定同 billing_repo_test.go：newPGRepos 每测试克隆私有库 + 分区 bootstrap。

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// payerOrgRow 直插一条 `payer_kind='org'` 的未结算行（P2 写面恒 NULL ⇒ 只能造数）。
// user_id 保留真实用户：两条车道的候选谓词都建立在 user_id/temp_balances 上，匿名行
// 会被 COALESCE(user_id,0) 分桶逻辑天然排除——那样断言就看不见白名单。
func payerOrgRow(t *testing.T, userID int64, requestID string, cost int64) int64 {
	t.Helper()
	var id int64
	require.NoError(t, pgSharedPool(t).QueryRow(context.Background(), `
INSERT INTO usage_logs (request_id, format, created_at, user_id, cost, payer_kind, payer_id)
VALUES ($1, 'openai-chat', now(), $2, $3, 'org', 7)
RETURNING id`, requestID, userID, cost).Scan(&id))
	return id
}

// payerOf 直查一行两列（nil = NULL）。
func payerOf(t *testing.T, id int64) (kind *string, payerID *int64) {
	t.Helper()
	var k sql.NullString
	var p sql.NullInt64
	require.NoError(t, pgSharedPool(t).QueryRow(context.Background(),
		`SELECT payer_kind, payer_id FROM usage_logs WHERE id = $1`, id).Scan(&k, &p))
	if k.Valid {
		kind = &k.String
	}
	if p.Valid {
		payerID = &p.Int64
	}
	return kind, payerID
}

// billedOf 直查 billed 翻转（车道取批/标记的断言面）。
func billedOf(t *testing.T, id int64) bool {
	t.Helper()
	var billed bool
	require.NoError(t, pgSharedPool(t).QueryRow(context.Background(),
		`SELECT billed FROM usage_logs WHERE id = $1`, id).Scan(&billed))
	return billed
}

// fetchUnbilledID 按 request_id 取行 id。
func fetchUnbilledID(t *testing.T, requestID string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, pgSharedPool(t).QueryRow(context.Background(),
		`SELECT id FROM usage_logs WHERE request_id = $1`, requestID).Scan(&id))
	return id
}

// TestUsageLogPayerBirthWritePathPG 出生写面（P2 恒 NULL）+ 写面接线缝（非 nil ⇒
// 真的落列，0017 的 CHECK 对新行生效）。零行为差异的核心断言：凡经 InsertBatch 进入
// usage_logs 的行两列都是 NULL。
func TestUsageLogPayerBirthWritePathPG(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()

	// ① 直调 InsertBatch（本层不盖章）：两列 NULL。生产路径的出生盖章在
	// proxy.logWithCtx（rm.payerID>0 才写），本层只负责「给值就落列」。
	seedUnbilled(t, repos, logFor(1, "payer-null"))
	birthID := fetchUnbilledID(t, "payer-null")
	kind, payerID := payerOf(t, birthID)
	require.Nil(t, kind, "InsertBatch 未收到 PayerKind ⇒ payer_kind 必须 NULL")
	require.Nil(t, payerID, "InsertBatch 未收到 PayerID ⇒ payer_id 必须 NULL")

	// ent 读面可用（QueryUsages 的 SELECT 展开全部 schema 列——head<17 即 42703，
	// 这正是 RequiredVersion 抬到 17 的判据）：返回行且不报错。
	rows, err := repos.QueryUsages(ctx, repository.UsageQuery{Limit: 10})
	require.NoError(t, err, "head=17 上 ent 读面必须可用（两列已在 schema 里）")
	require.Len(t, rows, 1)

	// ② 写面接线缝（P3 只改取值来源）：非 nil 值经同一 InsertBatch 真的落两列。
	org := logFor(1, "payer-org")
	org.PayerKind = new("org")
	org.PayerID = new(int64(7))
	seedUnbilled(t, repos, org)
	kind, payerID = payerOf(t, fetchUnbilledID(t, "payer-org"))
	require.NotNil(t, kind, "非 nil 值必须落列（写面已接线）")
	require.Equal(t, "org", *kind)
	require.NotNil(t, payerID)
	require.Equal(t, int64(7), *payerID)

	// ③ 0017 的 CHECK 对新行生效（NOT VALID 只跳过存量行校验）：kind 有值而 id 为
	// NULL 违反「成对」；值域外的 kind、非正 id 同样被拒。
	for _, c := range []struct {
		name string
		log  *domain.UsageLog
	}{
		{"kind with null id", func() *domain.UsageLog {
			l := logFor(1, "payer-kind-only")
			l.PayerKind = new("org")
			return l
		}()},
		{"id with null kind", func() *domain.UsageLog {
			l := logFor(1, "payer-id-only")
			l.PayerID = new(int64(7))
			return l
		}()},
		{"kind outside domain", func() *domain.UsageLog {
			l := logFor(1, "payer-kind-user")
			l.PayerKind = new("user")
			l.PayerID = new(int64(7))
			return l
		}()},
		{"non-positive id", func() *domain.UsageLog {
			l := logFor(1, "payer-id-zero")
			l.PayerKind = new("org")
			l.PayerID = new(int64(0))
			return l
		}()},
	} {
		err := repos.Usages.InsertBatch(ctx, []*domain.UsageLog{c.log})
		require.Error(t, err, "%s 必须被 0017 的 CHECK 拒绝", c.name)
		require.Contains(t, err.Error(), "usage_logs_payer_check", "%s 的拒绝必须来自 0017 的命名约束", c.name)
	}
}

// TestUsageLogPayerReadBackPG 读面回填锚（momus FG1 缺测）：QueryUsages 必须把 ent
// 行的 payer_kind/payer_id 显式映射回 domain.UsageLog。
//
// 漏映射是**静默 nil**——没有编译错、没有查询错误：写面值已经落库，读面却丢掉，
// P3 的报表/对账/`payer_is_org` 徽标一旦读它就会把组织付款记成个人付款（或反过来
// 读不到）。本用例用两条真库行钉住两个方向：
//   - org 行（P2 写面产不出来 ⇒ payerOrgRow 直插 'org'/7）⇒ 读回 ("org", 7)；
//   - 个人行（InsertBatch 出生行，两列 NULL）⇒ 读回 (nil, nil)。
//
// 变异验证：删掉 QueryUsages 的 PayerKind/PayerID 两行映射 ⇒ 本用例红（org 行读回
// nil）。
func TestUsageLogPayerReadBackPG(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()

	orgID := payerOrgRow(t, 1, "payer-read-org", 130)
	seedUnbilled(t, repos, logFor(1, "payer-read-personal"))

	rows, err := repos.QueryUsages(ctx, repository.UsageQuery{UserID: 1, Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 2, "同一用户的两行都必须被读面返回")

	byRequestID := make(map[string]*domain.UsageLog, len(rows))
	for _, row := range rows {
		byRequestID[row.RequestID] = row
	}

	// ① org 行：两列必须原样回填（值域与写入值逐字相等）。
	org, ok := byRequestID["payer-read-org"]
	require.True(t, ok, "org 行必须被 QueryUsages 返回")
	require.Equal(t, orgID, org.ID)
	require.NotNil(t, org.PayerKind, "读面必须回填 payer_kind（漏映射 = 静默 nil）")
	require.Equal(t, "org", *org.PayerKind)
	require.NotNil(t, org.PayerID, "读面必须回填 payer_id（漏映射 = 静默 nil）")
	require.Equal(t, int64(7), *org.PayerID)

	// ② 个人行：两列 NULL ⇒ domain 两字段 nil（不是空串/0——NULL 与零值不可混）。
	personal, ok := byRequestID["payer-read-personal"]
	require.True(t, ok, "个人行必须被 QueryUsages 返回")
	require.Nil(t, personal.PayerKind, "个人付款行 payer_kind 必须读回 nil")
	require.Nil(t, personal.PayerID, "个人付款行 payer_id 必须读回 nil")
}

// TestUsageLogPayerBootstrapColumnsPG 自举组（**只服务测试夹具/生成器**）必须产出
// 0017 的两列：两条路径（分区 bootstrap 建表 / DROP SCHEMA 后普通表→重建）都要有，
// 类型与可空性对齐 0017 迁移（varchar(8) NULL / bigint NULL）。
// 缺这组 = 自举库上 ent 读面 42703（同 0015/err_logs.attempt_ordinal 判例）。
func TestUsageLogPayerBootstrapColumnsPG(t *testing.T) {
	newPGRepos(t) // bootstrap 副作用（分区表路径建表）
	ctx := context.Background()
	pool := pgSharedPool(t)

	requirePayerColumns := func(where string) {
		t.Helper()
		for _, c := range []struct{ name, dataType, nullable string }{
			{"payer_kind", "character varying", "YES"},
			{"payer_id", "bigint", "YES"},
		} {
			var dt, nul string
			require.NoError(t, pool.QueryRow(ctx, `
SELECT data_type, is_nullable FROM information_schema.columns
 WHERE table_schema = current_schema() AND table_name = 'usage_logs' AND column_name = $1`, c.name).
				Scan(&dt, &nul), "%s：bootstrap 建表必须含 %s 列", where, c.name)
			require.Equal(t, c.dataType, dt, "%s：%s 类型", where, c.name)
			require.Equal(t, c.nullable, nul, "%s：%s 可空性", where, c.name)
		}
	}
	requirePayerColumns("分区表路径")

	// 普通表 → bootstrap DROP 重建路径（pgreg 同款：ent 无钩子建普通表 → 分区 bootstrap）。
	db := pgTestDB(t, pgtest.Clone(t))
	_, err := db.ExecContext(ctx, `DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;`)
	require.NoError(t, err)
	drv := entsql.OpenDB(dialect.Postgres, db)
	oldClient := ent.NewClient(ent.Driver(drv))
	require.NoError(t, oldClient.Schema.Create(ctx))
	repos2, err := repository.New(drv, true)
	require.NoError(t, err)
	require.NoError(t, repos2.EnsureUsageLogPartitioned(ctx, time.Now()))
	requirePayerColumns("DROP SCHEMA 重建路径")

	// 重建后写入面/读面都不 42703（InsertBatch 落 NULL 出生行 + ent 全列 SELECT）。
	require.NoError(t, repos2.Usages.InsertBatch(ctx, []*domain.UsageLog{logFor(1, "payer-rebuilt")}))
	rows, err := repos2.QueryUsages(ctx, repository.UsageQuery{Limit: 10})
	require.NoError(t, err, "自举重建后 ent 读面必须可用（缺列 = 42703）")
	require.Len(t, rows, 1)
	k, p := payerOf(t, fetchUnbilledID(t, "payer-rebuilt"))
	require.Nil(t, k, "自举重建后出生行 payer_kind 仍 NULL")
	require.Nil(t, p, "自举重建后出生行 payer_id 仍 NULL")
}

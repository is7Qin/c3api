// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// 0017_usage_log_payer 的真库形状证据（spec 2026-12-12-org-shared-balance §4.3/§4.6-8）。
//
// 迁移文本与 bootstrap 的同源性在 migrations_ddl_internal_test.go 逐字锚定；这里补
// 另外两半：
//   - 迁移真的把两列建到物理表上（类型/可空性/无默认值），down 真的拆干净
//     （down 链的逐字节复原在 runner_pg_test.go）；
//   - 那条合并 CHECK 在 **0017 落地时**必须仍是 NOT VALID（`convalidated = false`）。
//     VALIDATE 属 0018（独立事务只持 ShareUpdateExclusive）；在 0017 里提前 VALIDATE =
//     三次全表扫描全程被 ADD COLUMN 的 ACCESS EXCLUSIVE 罩住。这条断言是 0017 唯一的
//     防提前 VALIDATE 门——把它写成 true 就等于把 0018 的职责挪进 0017。
//   - 反过来，**0018 必须把同一约束 VALIDATE 掉**（`convalidated = true`）：否则 0018
//     的第一条语句就丢了，NOT VALID 会永远留在生产库上（新行合法、存量行从未被校验）。
//     两半合起来才是完整门：0017 不许 VALIDATE，0018 必须 VALIDATE。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestUsageLogPayerExpandShapePG 0017 的列形状 + 约束状态（真库）。
func TestUsageLogPayerExpandShapePG(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	// 先升到 0017 单独验证「只建 NOT VALID」这一半。
	_, err := Up(ctx, db, UpOptions{Target: 17, AllowContract: true})
	require.NoError(t, err)

	// 两列：可空成对语义 ⇒ 必须 NULL 可空；**无默认值**（NULL = 个人付款，不能靠
	// DEFAULT 造值）；类型逐字（varchar(8) / bigint）。
	for _, want := range []struct {
		name, dataType, nullable, def string
	}{
		{"payer_kind", "character varying", "YES", ""},
		{"payer_id", "bigint", "YES", ""},
	} {
		var dataType, nullable, def string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT data_type, is_nullable, COALESCE(column_default, '') FROM information_schema.columns
			  WHERE table_schema = 'public' AND table_name = 'usage_logs' AND column_name = $1`,
			want.name).Scan(&dataType, &nullable, &def),
			"usage_logs.%s 必须由 0017 建立（缺列 = 读面 42703）", want.name)
		require.Equal(t, want.dataType, dataType, "usage_logs.%s 类型", want.name)
		require.Equal(t, want.nullable, nullable, "usage_logs.%s 可空性", want.name)
		require.Equal(t, want.def, def, "usage_logs.%s 不得有默认值（NULL 是「个人付款」的事实）", want.name)
	}
	// 0017 只加两列，不得顺手带第四列/索引进来。
	var columnCount int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'usage_logs' AND column_name IN ('payer_kind', 'payer_id')`).
		Scan(&columnCount))
	require.Equal(t, 2, columnCount)
	var payerIndexExists bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexdef ILIKE '%payer_kind%')`).
		Scan(&payerIndexExists))
	require.False(t, payerIndexExists, "0017 不建 payer 索引（组织车道部分索引属 0018，有消费者才建）")

	// 合并 CHECK：一条、命名、**NOT VALID**、三条判据齐备。
	var (
		contype   string
		validated bool
		def       string
	)
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT contype, convalidated, pg_get_constraintdef(oid) FROM pg_constraint
		  WHERE conname = 'usage_logs_payer_check'`).Scan(&contype, &validated, &def),
		"usage_logs_payer_check 必须由 0017 建立")
	require.Equal(t, "c", contype, "必须是 CHECK 约束（不是 FK/UNIQUE）")
	require.False(t, validated,
		"0017 只建 NOT VALID：VALIDATE 属 0018（同事务校验会把 ACCESS EXCLUSIVE 持到 commit）")
	require.Contains(t, def, "NOT VALID", "pg_get_constraintdef 必须仍然报 NOT VALID")
	// 三条判据合成一条：成对 + 值域 + 正 id（少任何一条都是形状漏洞）。
	require.Contains(t, def, "payer_kind IS NULL")
	require.Contains(t, def, "payer_id IS NULL")
	require.Contains(t, def, "'org'::text", "值域必须是 'org'")
	require.Contains(t, def, "payer_id > 0", "payer_id 必须 > 0")

	// 0018 的另一半：升到 head 后同一约束必须被 VALIDATE（见文件头两半合并的判据）。
	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT convalidated FROM pg_constraint WHERE conname = 'usage_logs_payer_check'`).
		Scan(&validated))
	require.True(t, validated, "0018 必须 VALIDATE usage_logs_payer_check（独立事务只持 ShareUpdateExclusive）")
	require.NoError(t, db.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conname = 'usage_logs_payer_check'`).Scan(&def))
	require.NotContains(t, def, "NOT VALID", "VALIDATE 之后 pg_get_constraintdef 不得再报 NOT VALID")
	// 0018 建的正是组织车道部分索引（此前断言「不建」的那条在 head 上必然为真了）。
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public'
		                 AND indexname = 'usagelog_org_unbilled_id')`).
		Scan(&payerIndexExists))
	require.True(t, payerIndexExists, "0018 必须建组织车道部分索引 usagelog_org_unbilled_id")

	// 一条合并不是三条：同名 CHECK 只能有一行（三条会让 ADD COLUMN 的锁多扫两遍）。
	var checkCount int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_constraint
		  WHERE contype = 'c' AND conrelid = 'public.usage_logs'::regclass
		    AND conname LIKE 'usage_logs_payer%'`).Scan(&checkCount))
	require.Equal(t, 1, checkCount, "允许且仅允许一条合并的 payer CHECK")
}

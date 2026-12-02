// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// 0012/0013 的真库证据（spec 2026-12-01-cache-ttl-billing §6.1 #21 / R5.4）。
//
// 迁移文本与 bootstrap 的同源性在 migrations_ddl_internal_test.go 逐字锚定；这里补
// 另一半：「迁移真的把列建到了物理表上」，且类型/可空性/DEFAULT 与迁移文本一致。
// 缺这一条时，迁移文件写错（比如 ADD COLUMN 写进注释里）仍能通过纯文本锚。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestUsageLogCacheTTLColumnsExistAfterMigrate 覆盖 0013 的 usage_logs 两列 +
// 0012 的 price_entries 一列。token 列必须 `NOT NULL DEFAULT 0`（历史行/无 1h 用量
// = 0，不得让读面三态化）；两个价快照列可空（NULL = 无用量或未发布 1h 价）。
func TestUsageLogCacheTTLColumnsExistAfterMigrate(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)

	for _, want := range []struct {
		table, name, dataType, nullable, def string
	}{
		{"usage_logs", "cache_creation_1h_tokens", "bigint", "NO", "0"},
		{"usage_logs", "price_cache_creation_1h_millis", "bigint", "YES", ""},
		{"price_entries", "cache_write_1h_per_m", "bigint", "YES", ""},
	} {
		var dataType, nullable, def string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT data_type, is_nullable, COALESCE(column_default, '') FROM information_schema.columns
			  WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2`,
			want.table, want.name).Scan(&dataType, &nullable, &def),
			"%s.%s 必须由迁移建立（缺列 = 启动门拦不住的 42703）", want.table, want.name)
		require.Equal(t, want.dataType, dataType, "%s.%s 的类型", want.table, want.name)
		require.Equal(t, want.nullable, nullable, "%s.%s 的可空性", want.table, want.name)
		require.Equal(t, want.def, def, "%s.%s 的默认值", want.table, want.name)
	}
}

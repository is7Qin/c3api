// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// request_patch_pg_test.go 是 0004 的 adopt→up 面证据（spec 2026-11-26-custom-request-patch
// §4.2 评审 oracle m6 / §11.13）：
//
//	adopt 0001 或 0003 快照（账本丢失的存量库）→ up 到 head → template_exts.request_patch
//	存在且可写，版本门从 readonly 翻回 serve。
//
// adopt 是运维在账本丢失时唯一的出路，所以「收养出来的旧库仍能继续升级」必须是真 PG
// 证据，而不是注释：0004 是 expand，旧二进制不读新列；收养的库在 up 之前 head<4，
// RequiredVersion（当前 16）的启动门必须先把它判成 readonly（fail-fast），而不是等
// 第一次读 template_ext 时 42703。

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate/catalog"
)

// TestAdoptSnapshotThenUpAddsRequestPatch 覆盖两条收养入口：0001（老库基线）与
// 0003（0004 之前的历史 head）。
func TestAdoptSnapshotThenUpAddsRequestPatch(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		snapshot string
		upTo     int64
	}{
		{snapshot: "0001", upTo: 1},
		{snapshot: "0003", upTo: 3},
	}
	for _, tc := range cases {
		t.Run("adopt "+tc.snapshot, func(t *testing.T) {
			db := newEmptyDB(t)

			_, err := Up(ctx, db, UpOptions{Target: tc.upTo})
			require.NoError(t, err)
			require.Equal(t, versionRange(1, tc.upTo), appliedVersions(t, db), "版本号连续段（0001..tc.upTo）")

			// 抹掉账本 ⇒ 「有 schema、无账本」的存量库形态；adopt 是唯一出路。
			_, err = db.ExecContext(ctx, `DROP TABLE public.`+catalog.ControlTable)
			require.NoError(t, err)
			adopted, err := Adopt(ctx, db, AdoptOptions{Snapshot: tc.snapshot})
			require.NoError(t, err, "adopt %s 必须接受该快照形状", tc.snapshot)
			require.Len(t, adopted.Adopted, int(tc.upTo))
			require.Equal(t, OriginAdopted, adopted.Adopted[0].Origin)

			// 收养出来的库仍是旧 head：request_patch 还没补上，启动门必须拦成 readonly。
			require.False(t, relationColumnExists(t, db, "template_exts", "request_patch"),
				"%s 形状里没有 request_patch（它属 0004）", tc.snapshot)
			verdict, err := Verify(ctx, db)
			require.NoError(t, err)
			require.Equal(t, tc.upTo, verdict.DBHead)
			require.Equal(t, ModeReadonly, Decide(verdict).Mode,
				"head %d < RequiredVersion %d 必须 readonly（不是运行期 42703）", tc.upTo, RequiredVersion)

			// 升到 head（29）：0004..0029 全部落地（0001 收养还顺带补 0002/0003）。
			// 其中 0006 是 main 的 tier-force、0007 是 probe_rules、0008 是 probe 面的
			// 观测事实列与 account_conditions、0009 是分组价格覆盖的两张 raw SQL 表、
			// 0010 是 probe_rules.degraded_threshold、0011 是本树第一条 contract、
			// 0012 是 probe_rules.labels、0013 是第二条 contract（删阈值列）、
			// 0014 是 price_entries 的 1h 价列、0015 是 usage_logs 的两列 1h 缓存写
			// 事实、0016 是金额单位整体缩放（纯数据）、0017 是组织政策轴三表
			// （raw SQL 面）、0018 是 usage_logs 的付款主体两列、0019 是组织资金面
			// （两表 + 成员四列 + 组织车道索引）、0020 是组织邀请/审计两表、0021 是
			// 组织报表面（小时桶分区父表 + 两个 (org_id) 索引）、0022 是 temp_balances
			// 的未过期正额部分索引（纯 expand）、0023 是订阅制四张 raw SQL 表 + orders
			// 的四列（kind/subscription_id/cycle_index/segment）、0024 是第三条 contract
			// （temp_balances 外键改 CASCADE + orders 的两条部分唯一 + 一条同槽部分索引）
			// 之后是 0025 账号出口、0026 流式观测、0027 收银台截止时间、0028 账号重新接入、0029 人工订单凭证。
			// 含三条 contract ⇒ 必须显式 AllowContract。
			res, err := Up(ctx, db, UpOptions{AllowContract: true})
			require.NoError(t, err)
			require.Equal(t, int64(29), res.To)
			require.Equal(t, versionRange(1, 29), appliedVersions(t, db))

			verdict, err = Verify(ctx, db)
			require.NoError(t, err)
			require.True(t, verdict.Compatible(), strings.Join(verdict.Problems, "; "))
			require.Equal(t, ModeServe, Decide(verdict).Mode)

			// template_exts.request_patch 存在、可写、可读（custom 模板的 ext 行）。
			require.True(t, relationColumnExists(t, db, "template_exts", "request_patch"),
				"up 到 head 后 0004 的列必须存在")
			execScript(t, db, `
INSERT INTO public.templates (name, base_url, credential_type, supported_formats, models, format_models, model_mapping, updated_at, created_at)
VALUES ('patch-tpl', 'https://upstream.example.com/v1', 'custom', '["openai-chat"]'::jsonb, '[]'::jsonb, '{}'::jsonb, '{}'::jsonb, now(), now());
INSERT INTO public.template_exts (template_id, credential_type, request_patch)
VALUES (1, 'custom', '{"headers":{"x-a":"b"}}'::jsonb);
`)
			var equal bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT request_patch = '{"headers":{"x-a":"b"}}'::jsonb
				FROM public.template_exts WHERE template_id = 1`).Scan(&equal))
			require.True(t, equal, "request_patch 必须可写可读（jsonb round-trip）")
		})
	}
}

// versionRange 返回 [from, to] 的连续版本号（升序）。
func versionRange(from, to int64) []int64 {
	out := make([]int64, 0, to-from+1)
	for version := from; version <= to; version++ {
		out = append(out, version)
	}
	return out
}

// relationColumnExists 判断 public.<table> 是否有 <column>（information_schema 口径）。
func relationColumnExists(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                  WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2)`,
		table, column).Scan(&exists))
	return exists
}

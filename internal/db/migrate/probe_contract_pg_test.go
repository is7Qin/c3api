// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// probe_contract_pg_test.go 是 probe-facts-only 两条迁移的真库验收（spec §8.1 的
// A1/A2/A3）：
//
//	A1 `TestProbeThresholdMigration`       0010 在**存量 kind='latency' 规则**上原地升级
//	                                       成功，列/默认/回填/双向 CHECK 正确
//	A2 `TestProbeLegacyColumnsDropped`     三列与旧部分索引在 head 上确实不存在，
//	                                       依赖对象（表级 CHECK / 外键）随列消失
//	A3 `TestProbeContractDownRestoresShape` 0011 的 down 只还原形状，归一化（剥 attnum）
//	                                       后按行集合与升级中途捕获的 atExpand10 相等
//
// 为什么这三条不能只靠 head 快照：快照钉住的是「空库跑到 head 的形状」，它**看不见**
// 「存量数据能不能过 0010 的 CHECK」（C4 的现场）与「down 到底还原了什么」。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate/catalog"
)

// TestProbeThresholdMigration 是 **A1** 的锚点：0010 必须在**存量数据**上原地升级。
//
// 判别力（存档的是真实事故）：
//   - 去掉 `UPDATE … SET degraded_threshold = 0 WHERE kind <> 'answer'` ⇒ 存量
//     `kind='latency'` 行被 DEFAULT 填成 3，随后 ADD CONSTRAINT 在它们上 23514 ⇒
//     整条 0010 回滚、升级失败（评审 C4）；
//   - 把 CHECK 写成单向（只校验 answer 的区间）⇒ 下面两个「非法组合」插入会成功；
//   - 把 DEFAULT 改成 0 ⇒ 存量 answer 行的口径被改掉（历史默认是「连续答错 3 次」）。
func TestProbeThresholdMigration(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	// 升到 0009：此刻还没有 degraded_threshold，但 kind 列已在（0008）。
	_, err := Up(ctx, db, UpOptions{Target: 9})
	require.NoError(t, err)

	// 存量规则：一条 kind=latency（预算 1500）、一条 kind=answer（缺省口径）。
	execScript(t, db, `
INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, latency_budget_ms)
VALUES (0, 'legacy-latency', 'm', 'p', 60, 'latency', 1500),
       (0, 'legacy-answer',  'm', 'p', 60, 'answer',  0);
`)

	// 0010 必须在这些存量行上原地成功。
	_, err = Up(ctx, db, UpOptions{Target: 10})
	require.NoError(t, err, "0010 必须能在存量 kind<>'answer' 行上原地升级（C4）")

	// 列的形状：存在、非空、DEFAULT 3。
	var colDefault, nullable string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT column_default, is_nullable FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'probe_rules'
		    AND column_name = 'degraded_threshold'`).Scan(&colDefault, &nullable))
	require.Equal(t, "3", colDefault, "列 DEFAULT 必须是 3（存量 answer 行的历史口径）")
	require.Equal(t, "NO", nullable, "阈值必须 NOT NULL（0 是「不适用」，NULL 会让判据三态化）")

	// 回填：latency 行必须是 0，answer 行保持 DEFAULT 3。
	var latencyThreshold, answerThreshold int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT degraded_threshold FROM public.probe_rules WHERE name = 'legacy-latency'`).
		Scan(&latencyThreshold))
	require.Zero(t, latencyThreshold, "存量非 answer 行必须被回填成 0（否则 CHECK 拒绝整条迁移）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT degraded_threshold FROM public.probe_rules WHERE name = 'legacy-answer'`).
		Scan(&answerThreshold))
	require.Equal(t, 3, answerThreshold, "存量 answer 行保持历史口径 3")

	// 两个非法组合都必须被 CHECK 拒（23514 + 约束名可归因）。
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold)
		 VALUES (0, 'bad-answer-zero', 'm', 'p', 60, 'answer', 0)`)
	require.Error(t, err, "kind=answer 且阈值 0 必须被拒（0 会让每次探测都判降智）")
	require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk")
	require.Contains(t, err.Error(), "23514")
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, latency_budget_ms, degraded_threshold)
		 VALUES (0, 'bad-latency-three', 'm', 'p', 60, 'latency', 1500, 3)`)
	require.Error(t, err, "kind<>answer 且阈值非 0 必须被拒（假旋钮）")
	require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk")

	// 上界也真的生效（101 越界）。
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold)
		 VALUES (0, 'bad-answer-101', 'm', 'p', 60, 'answer', 101)`)
	require.Error(t, err, "阈值上界 100 必须被 CHECK 挡住")
	require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk")
}

// TestProbeLegacyColumnsDropped 是 **A2** 的锚点：0011 之后，三列与旧的部分索引在
// head 上确实不存在，依赖它们的约束也随列消失。
//
// 为什么要逐个点名而不是只比 head 快照：快照是「一张整体的形状」，它在 contract
// 写错时给出的只是「多一行/少一行」；本用例把「哪一列、哪条约束、哪个索引」变成
// 可归因的断言（`probe_rules.group_id` 尤其容易被某个 backfill 顺手加回来）。
func TestProbeLegacyColumnsDropped(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)

	for _, gone := range []struct{ table, column string }{
		{"probe_rule_state", "outcome"},
		{"probe_rule_state", "reason"},
		{"probe_rules", "group_id"},
	} {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			                 WHERE table_schema = 'public' AND table_name = $1
			                   AND column_name = $2)`, gone.table, gone.column).Scan(&exists))
		require.False(t, exists, "head 上不得再有 %s.%s（0011 的 contract）", gone.table, gone.column)
	}

	// 依赖对象随列消失（PG 的依赖语义；这里断言它**真的**消失了，而不是只相信语义）。
	for _, con := range []string{"probe_rule_state_outcome_chk", "probe_rules_group_fk"} {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = $1)`, con).Scan(&exists))
		require.False(t, exists, "约束 %s 必须随其依赖列一起消失", con)
	}
	var indexExists bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes
		                 WHERE schemaname = 'public' AND indexname = 'probe_rule_state_degraded')`).
		Scan(&indexExists))
	require.False(t, indexExists, "0011 必须删掉旧的 degraded 部分索引（谓词里写死了阈值 3）")

	// head 快照与真实库一致（快照是 generator 产物，这里只作交叉验证）。
	got, err := Inspect(ctx, db)
	require.NoError(t, err)
	want, err := Snapshot("0013")
	require.NoError(t, err)
	require.Equal(t, want.Static, got.Static, "head 必须与 0013 快照逐字节相等")
	for _, line := range got.Lines() {
		require.NotContains(t, line, "probe_rule_state|outcome|")
		require.NotContains(t, line, "probe_rules|name=group_id|")
	}
}

// TestProbeContractDownRestoresShape 是 **A3** 的第二半：0011 的 down 必须把形状
// 复原到升级中途的 atExpand10；contract 之后的 0012/0013 回滚同理逐段复原。
//
// 判据只能是「归一化 + 按行集合」：`ADD COLUMN` 只能追加，down 重建的
// `group_id`/`outcome`/`reason` 必然拿到新 attnum（18/19/18），而 catalog 指纹刻意
// 含 attnum、行序也由含 attnum 的整行文本决定 ⇒ 逐字节比较在这里是**错的判据**。
// 本用例把这条纪律写进断言本身：`requireSameShapeIgnoringAttnum`。
//
// ⚠ 0012/0013 的 down 不重建列（只 DROP COLUMN），剩余列 attnum 不漂移 ⇒ 那两步
// 用 `require.Equal(Static)` 的逐字节判据（更强，别为「统一」降级成归一化）。
func TestProbeContractDownRestoresShape(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	_, err := Up(ctx, db, UpOptions{Target: 10})
	require.NoError(t, err)
	atExpand10, err := Inspect(ctx, db)
	require.NoError(t, err)

	// 写入一行规则：contract 会删掉 group_id/outcome/reason 三列，down 只还原形状，
	// **不**还原这三列上的历史值（down 文件头已明示）。这里只造一行规则（不引入
	// accounts/templates 的 NOT NULL 噪音），用来证明 down 不动数据行。
	execScript(t, db, `
INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold)
VALUES (0, 'down-probe', 'm', 'p', 60, 'answer', 3);
`)

	// up 段分三段捕获（0011 是 contract，必须显式 AllowContract；0012/0013 是它之后
	// 的连续 expand）：
	contractRes, err := Up(ctx, db, UpOptions{Target: 11, AllowContract: true})
	require.NoError(t, err)
	require.Equal(t, int64(11), contractRes.To)
	atContract11, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{Target: 12})
	require.NoError(t, err)
	at0012, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{})
	require.NoError(t, err)
	atHead, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.NotEmpty(t, catalog.Missing(atExpand10, atHead), "前提：0011 真的删了对象")

	// —— down 段一：回滚 0013（usage_logs 表尾两列）⇒ 逐字节回到 at0012 ——
	rolled13, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled13.Rolled, 1)
	require.Equal(t, int64(13), rolled13.Rolled[0].Version, "回滚的是 0013")
	after0013, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0012.Static, after0013.Static,
		"0013 的 down 必须把 catalog 逐字节复原到 at0012")

	// —— down 段二：回滚 0012（price_entries 1h 价列）⇒ 逐字节回到 0011 快照 ——
	rolled12, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled12.Rolled, 1)
	require.Equal(t, int64(12), rolled12.Rolled[0].Version, "回滚的是 0012")
	frozen0011, err := Snapshot("0011")
	require.NoError(t, err)
	after0012, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atContract11.Static, after0012.Static,
		"0012 的 down 必须把 catalog 逐字节复原到 atContract11")
	require.Equal(t, frozen0011.Static, after0012.Static,
		"0012 的 down 之后必须与 0011 冻结快照逐字节相等")

	// —— down 段三：回滚 0011（contract 的逆操作）⇒ 归一化后回到 atExpand10 ——
	rolled11, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled11.Rolled, 1)
	require.Equal(t, int64(11), rolled11.Rolled[0].Version, "回滚的是 0011")

	after, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, atExpand10, after,
		"0011 的 down 必须把形状归一化后复原到 atExpand10")

	// 数据仍在（down 只删/加列，不动行）：证明「down 不还原数据」的只有那三列的值。
	var n int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM public.probe_rules`).Scan(&n))
	require.Equal(t, 1, n)

	// 回滚之后还能再升上去（contract 可重复执行，0012/0013 的加列也随之重放）。
	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	again, err := Inspect(ctx, db)
	require.NoError(t, err)
	// expand 加列被 down/up 之后 attnum 必变大（catalog 指纹含 attnum）⇒ 幂等断言
	// 只能是归一化后按行集合相等。
	requireSameShapeIgnoringAttnum(t, atHead, again,
		"down → up 之后必须回到同一个 head 形状（contract 幂等；expand 加列的 attnum 必然漂移）")
}

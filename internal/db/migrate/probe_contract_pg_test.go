// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// probe_contract_pg_test.go 是 probe 面三条 migration 的真库验收
// （probe-facts-only §8.1 的 A1/A2/A3 + probe-labels-picker §8.1 的 A2/A3）：
//
//	A1 `TestProbeThresholdMigration`       0010 在**存量 kind='latency' 规则**上原地升级
//	                                       成功，列/默认/回填/双向 CHECK 正确
//	A2 `TestProbeLegacyColumnsDropped`     三列与旧部分索引在 head 上确实不存在，
//	                                       依赖对象（表级 CHECK / 外键）随列消失；
//	                                       head 快照（0015）与真实库逐字节相等
//	A3 `TestProbeContractDownRestoresShape` 0015/0014 的 down 逐字节复原（只删列），
//	                                       0013 的 down 只还原形状，归一化（剥 attnum）
//	                                       后按行集合与升级中途捕获的 atExpand12 相等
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

	// 0013 的 contract：阈值列与它的双向 CHECK 在 head 上不存在（A2 的第二半）。
	require.False(t, relationColumnExists(t, db, "probe_rules", "degraded_threshold"),
		"head 上不得再有 probe_rules.degraded_threshold（0013 的 contract）")
	var thresholdChkGone bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'probe_rules_degraded_threshold_chk')`).
		Scan(&thresholdChkGone))
	require.True(t, thresholdChkGone, "probe_rules_degraded_threshold_chk 必须随列消失")

	// head 快照与真实库一致（快照是 generator 产物，这里只作交叉验证）。
	got, err := Inspect(ctx, db)
	require.NoError(t, err)
	want, err := Snapshot(headSnapshotTag(t))
	require.NoError(t, err)
	require.Equal(t, want.Static, got.Static, "head 必须与 head 快照逐字节相等")
	for _, line := range got.Lines() {
		require.NotContains(t, line, "probe_rule_state|outcome|")
		require.NotContains(t, line, "probe_rules|name=group_id|")
	}
}

// TestProbeContractDownRestoresShape 是 **A3** 的第二半：head 上的 contract（0013）
// 的 down 必须把形状复原到升级中途的 atExpand12。
//
// 判据只能是「归一化 + 按行集合」：`ADD COLUMN` 只能追加，down 重建的
// `degraded_threshold` 必然拿到新 attnum，而 catalog 指纹刻意含 attnum、行序也由含
// attnum 的整行文本决定 ⇒ 逐字节比较在这里是**错的判据**。
// 本用例把这条纪律写进断言本身：`requireSameShapeIgnoringAttnum`。
//
// 为什么锚是 12 而不是 11：0013 是 contract，它的 down 只能回到「contract 之前」⇒
// 12（0012 是纯 expand，没有独立快照，形状只能在升级途中捕获）。
//
// ⚠ 0015/0014 的 down 不重建列（只 DROP COLUMN），剩余列 attnum 不漂移 ⇒ 那两步用
// `require.Equal(Static)` 的逐字节判据（更强，别为「统一」降级成归一化）。
func TestProbeContractDownRestoresShape(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	_, err := Up(ctx, db, UpOptions{Target: 12, AllowContract: true})
	require.NoError(t, err)
	atExpand12, err := Inspect(ctx, db)
	require.NoError(t, err)

	// 写入一行规则：contract 会删掉 degraded_threshold 列（连同它的双向 CHECK），
	// down 只还原形状，**不**还原这一列上的历史值（down 文件头已明示）。这里只造一行
	// 规则（不引入 accounts/templates 的 NOT NULL 噪音），用来证明 down 不动数据行。
	execScript(t, db, `
INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold,
                                labels)
VALUES (0, 'down-probe', 'm', 'p', 60, 'answer', 7,
        '{"probe.quality":{"value":"degraded","when":{"min_consecutive_answer_failures":7}}}'::jsonb);
`)

	// up 段分步捕获（0013/0024 是 contract，必须显式 AllowContract；0014…0023 是它们
	// 之后的连续 expand）：每个中间形状都是下一条迁移 down 的唯一可比的锚。
	_, err = Up(ctx, db, UpOptions{Target: 13, AllowContract: true})
	require.NoError(t, err)
	atHead13, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{Target: 14})
	require.NoError(t, err)
	at0014, err := Inspect(ctx, db)
	require.NoError(t, err)

	// 0015 加 1h 缓存写两列；0016 是**纯数据**迁移（金额单位整体缩放）——at0016 既是
	// 0017 的 down 锚，也是「0016 不改形状」的本地证据。
	_, err = Up(ctx, db, UpOptions{Target: 15})
	require.NoError(t, err)
	_, err = Up(ctx, db, UpOptions{Target: 16})
	require.NoError(t, err)
	at0016, err := Inspect(ctx, db)
	require.NoError(t, err)
	frozen0016Up, err := Snapshot("0016")
	require.NoError(t, err)
	require.Equal(t, frozen0016Up.Static, at0016.Static,
		"0016 是纯数据迁移：catalog 必须与 0016 冻结快照逐字节相同（= 0015 快照）")

	// 0017 组织政策轴三表；0018 usage_logs 付款主体两列 + NOT VALID CHECK；
	// 0019 组织资金面（两表 + 四列 + 组织车道索引 + 0018 的 VALIDATE）；
	// 0020 组织邀请/审计两表；0021 组织报表面（分区父表 + 两个索引）；
	// 0022 temp_balances 未过期正额部分索引（纯 expand，不改形状）= head。
	_, err = Up(ctx, db, UpOptions{Target: 17})
	require.NoError(t, err)
	at0017, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{Target: 18})
	require.NoError(t, err)
	at0018, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{Target: 19})
	require.NoError(t, err)
	at0019, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{Target: 20})
	require.NoError(t, err)
	at0020, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{Target: 21})
	require.NoError(t, err)
	at0021, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{Target: 22})
	require.NoError(t, err)
	at0022, err := Inspect(ctx, db)
	require.NoError(t, err)

	// 0023（订阅四表 + orders 四列）与 0024（契约步）分两步升：0024 是 contract，
	// 默认 `UpOptions` 会拒；at0023 和 at0024 分别是 0024、0025 的 down 锚。
	_, err = Up(ctx, db, UpOptions{Target: 23})
	require.NoError(t, err)
	at0023, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{Target: 24, AllowContract: true})
	require.NoError(t, err)
	at0024, err := Inspect(ctx, db)
	require.NoError(t, err)
	_, err = Up(ctx, db, UpOptions{Target: 25})
	require.NoError(t, err)
	at0025, err := Inspect(ctx, db)
	require.NoError(t, err)
	_, err = Up(ctx, db, UpOptions{Target: 26})
	require.NoError(t, err)
	at0026, err := Inspect(ctx, db)
	require.NoError(t, err)
	_, err = Up(ctx, db, UpOptions{Target: 27})
	require.NoError(t, err)
	at0027, err := Inspect(ctx, db)
	require.NoError(t, err)
	_, err = Up(ctx, db, UpOptions{Target: 28})
	require.NoError(t, err)
	at0028, err := Inspect(ctx, db)
	require.NoError(t, err)
	_, err = Up(ctx, db, UpOptions{})
	require.NoError(t, err)
	atHead, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.NotEmpty(t, catalog.Missing(atExpand12, atHead), "前提：0013 真的删了对象")
	require.NotEmpty(t, catalog.Missing(at0021, at0020), "前提：0021 真的加了一张表 + 两个索引")
	require.NotEmpty(t, catalog.Missing(at0022, at0021), "前提：0022 真的加了一条部分索引")
	require.NotEmpty(t, catalog.Missing(at0023, at0022), "前提：0023 真的加了四表 + orders 四列")
	require.NotEmpty(t, catalog.Missing(at0024, at0023), "前提：0024 真的加了三条索引")
	require.NotEmpty(t, catalog.Missing(at0025, at0024), "前提：0025 真的加了账号出口列")
	require.NotEmpty(t, catalog.Missing(at0026, at0025), "前提：0026 真的加了流式观测列")
	require.NotEmpty(t, catalog.Missing(at0027, at0026), "前提：0027 真的加了收银台截止时间")
	require.NotEmpty(t, catalog.Missing(at0028, at0027), "前提：0028 真的加了额度证明、集合水位与活号索引")
	require.NotEmpty(t, catalog.Missing(atHead, at0028), "前提：0029 真的加了人工订单凭证表")

	rolled29, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled29.Rolled, 1)
	require.Equal(t, int64(29), rolled29.Rolled[0].Version)
	after0029, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0028.Static, after0029.Static, "0029 的 down 必须逐字节回到 at0028")

	rolled28, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled28.Rolled, 1)
	require.Equal(t, int64(28), rolled28.Rolled[0].Version)
	after0028, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0027.Static, after0028.Static, "0028 的 down 必须逐字节回到 at0027")

	rolled27, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled27.Rolled, 1)
	require.Equal(t, int64(27), rolled27.Rolled[0].Version)
	after0027, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0026.Static, after0027.Static, "0027 的 down 必须逐字节回到 at0026")

	rolled26, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled26.Rolled, 1)
	require.Equal(t, int64(26), rolled26.Rolled[0].Version)
	after0026, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0025.Static, after0026.Static, "0026 的 down 必须逐字节回到 at0025")

	rolled25, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled25.Rolled, 1)
	require.Equal(t, int64(25), rolled25.Rolled[0].Version)
	after0025, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0024.Static, after0025.Static, "0025 的 down 必须逐字节回到 at0024")

	// —— down 段（负八）：回滚 0024（契约步）⇒ 逐字节回到 at0023 ——
	rolled24, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled24.Rolled, 1)
	require.Equal(t, int64(24), rolled24.Rolled[0].Version, "回滚的是 0024")
	after0024, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0023.Static, after0024.Static,
		"0024 的 down 必须把 catalog 逐字节复原到 at0023（DROP 三条索引 + 外键动作改回 NO ACTION）")

	// —— down 段（负七）：回滚 0023（订阅四表 + orders 四列，纯 expand）⇒ 逐字节回到
	// at0022（down 只 DROP TABLE / DROP INDEX / DROP COLUMN，既有列不重建 ⇒ attnum 不漂移）——
	rolled23, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled23.Rolled, 1)
	require.Equal(t, int64(23), rolled23.Rolled[0].Version, "回滚的是 0023")
	after0023, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0022.Static, after0023.Static,
		"0023 的 down 必须把 catalog 逐字节复原到 at0022（DROP TABLE + DROP COLUMN）")

	// —— down 段（负六）：再回滚 0022（temp_balances 未过期正额部分索引，纯 expand）⇒
	// 逐字节回到 at0021 ——
	rolled22, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled22.Rolled, 1)
	require.Equal(t, int64(22), rolled22.Rolled[0].Version, "回滚的是 0022")
	after0022, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0021.Static, after0022.Static,
		"0022 的 down 必须把 catalog 逐字节复原到 at0021（DROP INDEX）")

	// —— down 段（负五）：回滚 0021（组织日桶分区父表 + 两个 (org_id) 索引，纯 expand）⇒
	// 逐字节回到 at0020 ——
	rolled21, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled21.Rolled, 1)
	require.Equal(t, int64(21), rolled21.Rolled[0].Version, "回滚的是 0021")
	after0021, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0020.Static, after0021.Static,
		"0021 的 down 必须把 catalog 逐字节复原到 at0020（DROP TABLE + DROP INDEX）")

	// —— down 段（负四）：回滚 0020（组织邀请/审计两表，纯 expand）⇒ 逐字节回到 at0019
	// （down 只 DROP 表，索引/序列随表消失，既有对象一个都不动）——
	rolled20, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled20.Rolled, 1)
	require.Equal(t, int64(20), rolled20.Rolled[0].Version, "回滚的是 0020")
	for _, table := range []string{"org_invites", "org_audit_log"} {
		require.False(t, relationExists(t, db, table), "0020 的 down 必须删掉 %s", table)
	}
	after0020, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0019.Static, after0020.Static,
		"0020 的 down 必须把 catalog 逐字节复原到 at0019")

	// —— down 段（负三）：回滚 0019（组织资金面）⇒ 与 at0018 **同形**（VALIDATE 不可逆，
	// 只忽略 validated= 位：0019 的 VALIDATE 让 usage_logs_payer_check 的 convalidated
	// 从 false 变 true，down 没有逆操作）——
	rolled19, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled19.Rolled, 1)
	require.Equal(t, int64(19), rolled19.Rolled[0].Version, "回滚的是 0019")
	after0019, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringConstraintValidation(t, at0018, after0019,
		"0019 的 down 必须把 catalog 复原到 at0018（VALIDATE 不可逆 ⇒ 只忽略 validated= 位）")
	require.False(t, relationColumnExists(t, db, "org_wallets", "settled_cost_total"),
		"0019 的 down 必须删掉 org_wallets（整表消失）")

	// —— down 段（负二）：回滚 0018（usage_logs 付款主体两列 + NOT VALID CHECK）⇒
	// 逐字节回到 at0017（down 只 DROP COLUMN，不重建列 ⇒ 剩余 attnum 不漂移）——
	rolled18, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled18.Rolled, 1)
	require.Equal(t, int64(18), rolled18.Rolled[0].Version, "回滚的是 0018")
	after0018, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0017.Static, after0018.Static,
		"0018 的 down 必须把 catalog 逐字节复原到 at0017")

	// —— down 段（负一）：回滚 0017（组织政策轴三表）⇒ 逐字节回到 **0016 冻结快照**
	// （= at0016；down 只 DROP 表，不重建列 ⇒ 剩余 attnum 不漂移）——
	rolled17, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled17.Rolled, 1)
	require.Equal(t, int64(17), rolled17.Rolled[0].Version, "回滚的是 0017")
	after0017, err := Inspect(ctx, db)
	require.NoError(t, err)
	frozen0016, err := Snapshot("0016")
	require.NoError(t, err)
	require.Equal(t, frozen0016.Static, after0017.Static,
		"0017 的 down 必须把 catalog 逐字节复原到 0016 冻结快照")

	// —— down 段零：回滚 0016（纯数据：金额单位缩放）⇒ catalog 必须逐字节不变 ——
	rolled16, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled16.Rolled, 1)
	require.Equal(t, int64(16), rolled16.Rolled[0].Version, "回滚的是 0016")
	after0016, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0016.Static, after0016.Static,
		"0016 是纯数据迁移，down 不得改动 catalog")

	// —— down 段一：再回滚 0015（usage_logs 表尾两列）⇒ 逐字节回到 at0014 ——
	rolled15, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled15.Rolled, 1)
	require.Equal(t, int64(15), rolled15.Rolled[0].Version, "回滚的是 0015")
	after0015, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0014.Static, after0015.Static,
		"0015 的 down 必须把 catalog 逐字节复原到 at0014")

	// —— down 段二：回滚 0014（price_entries 1h 价列）⇒ 逐字节回到 atHead13 ——
	rolled14, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled14.Rolled, 1)
	require.Equal(t, int64(14), rolled14.Rolled[0].Version, "回滚的是 0014")
	after0014, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, atHead13.Static, after0014.Static,
		"0014 的 down 必须把 catalog 逐字节复原到 atHead13")

	// —— down 段三：回滚 0013（contract 的逆操作）⇒ 归一化后回到 atExpand12 ——
	rolled, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled.Rolled, 1)
	require.Equal(t, int64(13), rolled.Rolled[0].Version, "回滚的是 0013")

	// down 从**当前** labels 反推列值（历史值已被 up 的 DROP COLUMN 丢掉）：
	// 'down-probe' 的种子 label 阈值是 7 ⇒ 列回填成 7，而不是列 DEFAULT 3。
	var backfilled int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT degraded_threshold FROM public.probe_rules WHERE name = 'down-probe'`).Scan(&backfilled))
	require.Equal(t, 7, backfilled, "down 必须从 labels 反推阈值（否则回滚后的旧二进制看到 3）")
	after, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, atExpand12, after,
		"0013 的 down 必须把形状归一化后复原到 atExpand12")

	// —— down 段四：再回滚 0012（纯 expand 的逆序拆除）⇒ 归一化后回到 0011 快照 ——
	rolled12, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled12.Rolled, 1)
	require.Equal(t, int64(12), rolled12.Rolled[0].Version, "回滚的是 0012")
	frozen0011, err := Snapshot("0011")
	require.NoError(t, err)
	after0012, err := Inspect(ctx, db)
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, frozen0011, after0012,
		"0012 的 down 必须把形状归一化后复原到 0011 冻结快照")

	// 数据仍在（down 只删/加列，不动行）：证明「down 不还原数据」的只有那一列的值。
	var n int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM public.probe_rules`).Scan(&n))
	require.Equal(t, 1, n)

	// 回滚之后还能再升上去（contract 可重复执行，0012/0014…0023 的加列与索引也随之重放）。
	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	again, err := Inspect(ctx, db)
	require.NoError(t, err)
	// expand 加列被 down/up 之后 attnum 必变大（catalog 指纹含 attnum）⇒ 幂等断言
	// 只能是归一化后按行集合相等。
	requireSameShapeIgnoringAttnum(t, atHead, again,
		"down → up 之后必须回到同一个 head 形状（contract 幂等；expand 加列的 attnum 必然漂移）")
}

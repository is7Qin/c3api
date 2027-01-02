// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// probe_labels_pg_test.go 是 probe-labels-picker 两条迁移的真库验收（spec §8 的 A1/A2）：
//
//	A1 `TestProbeLabelsBackfill`        0012 在**存量库**上把 `degraded_threshold` 翻译成
//	                                    种子 label：answer 行得到种子（阈值取自旧列）、
//	                                    非 answer 行得到 `{}`、幂等重跑不改写
//	A2 `TestProbeThresholdColumnDropped` 0013 删列 + 删 0010 的 CHECK；head 快照由 generator
//	                                    产出且逐字节相等；**down 在合法大阈值（1e11）上也能
//	                                    复原**（钳制必须在 numeric 空间）
//
// 为什么不能只靠 head 快照：快照钉住的是「空库跑到 head 的形状」，它看不见「存量数据
// 能不能被 0012 正确翻译」，也看不见「0013 的 down 在有真实数据的库上能不能跑完」。
// 后者尤其贵：`::int` 先转再钳制会让一个**完全合法**的 label 声明（阈值 ≥1 无上界）
// 把整条回滚变成 `integer out of range` —— 那时生产上只剩「恢复备份」一条路。

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestProbeLabelsBackfill 是 **A1** 的锚点：0012 的回填把上一单的规则级阈值就地翻译成
// `probe.quality=degraded` 的 label 声明。
//
// 判别力（每条都对应一个「做错就在存量库上静默错值」的形态）：
//   - 回填条件写成 `kind = 'answer'` 而不是 `degraded_threshold > 0`：等价（0010 的双向
//     CHECK），但前者在 0013 之后仍然成立——这里钉的是**结果**（answer 有种子、其它 k/0），
//     条件写法不影响断言；
//   - 幂等键漏掉 `labels = '{}'::jsonb` ⇒ 用户改过的 label 被回填覆盖，子用例 3 红；
//   - 阈值搬错字段（例如搬成 `min_consecutive_failures`）⇒ 子用例 3 的 JSONEq 红——
//     那条 label 会在**非 answer** 规则上命中，正是 spec §4.2 要消灭的假旋钮；
//   - 非 answer 行也被回填 ⇒ 子用例 2 红（`degraded_threshold` 恒 0 的行不该有 label）。
func TestProbeLabelsBackfill(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	// 升到 0011（contract，需显式 AllowContract）：此刻 labels 还不存在、阈值列在。
	_, err := Up(ctx, db, UpOptions{Target: 11, AllowContract: true})
	require.NoError(t, err)
	require.True(t, relationColumnExists(t, db, "probe_rules", "degraded_threshold"),
		"前提：0011 上阈值列仍在（0013 才删）")
	require.False(t, relationColumnExists(t, db, "probe_rules", "labels"),
		"前提：0011 上 labels 还没有（0012 才加）")

	// 存量规则：三条 answer（阈值 3/7/100）、两条非 answer（latency/reachability，阈值 0）。
	execScript(t, db, `
INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold)
VALUES (0, 'answer-3',   'm', 'p', 60, 'answer',       3),
       (0, 'answer-7',   'm', 'p', 60, 'answer',       7),
       (0, 'answer-100', 'm', 'p', 60, 'answer',     100),
       (0, 'reach-0',    'm', 'p', 60, 'reachability',  0);
INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, latency_budget_ms, degraded_threshold)
VALUES (0, 'latency-0', 'm', 'p', 60, 'latency', 1500, 0);
`)

	// 0012 必须在这些存量行上原地成功（纯 expand ⇒ 不需要 AllowContract）。
	_, err = Up(ctx, db, UpOptions{Target: 12})
	require.NoError(t, err, "0012 必须能在存量数据上原地升级")

	// ① answer 行：阈值原样搬进 `when.min_consecutive_answer_failures`（不是
	// `min_consecutive_failures`——后者没有 kind 前置项，会在非 answer 规则上命中）。
	for name, threshold := range map[string]int{"answer-3": 3, "answer-7": 7, "answer-100": 100} {
		var got string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT labels::text FROM public.probe_rules WHERE name = $1`, name).Scan(&got))
		require.JSONEq(t, fmt.Sprintf(
			`{"probe.quality":{"value":"degraded","when":{"min_consecutive_answer_failures":%d}}}`, threshold),
			got, "%s 的阈值必须原样搬进种子 label", name)
	}

	// ② 非 answer 行：`degraded_threshold = 0`（0010 的双向 CHECK）⇒ 不回填，保持 `{}`。
	for _, name := range []string{"reach-0", "latency-0"} {
		var got string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT labels::text FROM public.probe_rules WHERE name = $1`, name).Scan(&got))
		require.JSONEq(t, `{}`, got, "%s 是非 answer 规则（阈值恒 0）⇒ 不得有 label", name)
	}

	// ③ 幂等：用户已经写过的标签**不得**被回填覆盖（幂等键就是 `labels = '{}'::jsonb`）。
	_, err = db.ExecContext(ctx,
		`UPDATE public.probe_rules SET labels = '{"probe.quality":{"value":"degraded","when":{"min_consecutive_answer_failures":9}}}'::jsonb
		  WHERE name = 'answer-3'`)
	require.NoError(t, err)
	// 原样重跑 0012 的回填语句（与 up 文件逐字一致）：只有仍为 `{}` 的行会被补。
	execScript(t, db, `
UPDATE public.probe_rules
   SET labels = jsonb_build_object('probe.quality',
              jsonb_build_object('value', 'degraded',
                                 'when', jsonb_build_object('min_consecutive_answer_failures', degraded_threshold)))
 WHERE degraded_threshold > 0 AND labels = '{}'::jsonb;
`)
	var userJSON string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT labels::text FROM public.probe_rules WHERE name = 'answer-3'`).Scan(&userJSON))
	require.JSONEq(t,
		`{"probe.quality":{"value":"degraded","when":{"min_consecutive_answer_failures":9}}}`,
		userJSON, "幂等键是 labels = '{}'：用户改过的 label 不得被回填覆盖")

	// ④ shape CHECK 真的生效：labels 必须是 object（`null`/数组/标量都不可入库）。
	// 它是 DB 层唯一能表达的约束（键是动态的，逐键形状只能在 domain.ParseLabels 里）。
	for _, bad := range []string{`'null'`, `'[]'`, `'5'`} {
		_, err = db.ExecContext(ctx,
			`UPDATE public.probe_rules SET labels = `+bad+`::jsonb WHERE name = 'answer-7'`)
		require.Error(t, err, "labels 必须是 jsonb object：%s 必须被 shape CHECK 拒绝", bad)
		require.Contains(t, err.Error(), "probe_rules_labels_shape_chk")
	}
}

// TestProbeThresholdColumnDropped 是 **A2** 的锚点：0013 之后阈值列与它的双向 CHECK
// 在 head 上确实不存在；head 快照（generator 产物）与真实库逐字节相等；down 在
// 「label 阈值 = 1e11」这类**合法**输入上仍然能复原。
//
// 判别力：
//   - 只删约束不删列（或反之）⇒ 前两条断言红；
//   - 快照忘了重生成 ⇒ Static 断言红（这正是「生成物不许手改」的机械门）；
//   - down 的钳制写成 `GREATEST(1, LEAST(100, x::int))`（先转 int）⇒ 1e11 直接
//     `integer out of range`，整条回滚失败 ⇒ 最后一段红（spec R3 MUST-1）。
func TestProbeThresholdColumnDropped(t *testing.T) {
	ctx := context.Background()

	t.Run("head 上列与双 CHECK 都不存在且与快照逐字节相等", func(t *testing.T) {
		db := newEmptyDB(t)
		_, err := Up(ctx, db, UpOptions{AllowContract: true})
		require.NoError(t, err)

		require.False(t, relationColumnExists(t, db, "probe_rules", "degraded_threshold"),
			"0013 之后 probe_rules.degraded_threshold 必须不存在")
		var chkExists bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'probe_rules_degraded_threshold_chk')`).
			Scan(&chkExists))
		require.False(t, chkExists, "0010 的双向 CHECK 必须随列消失")
		// 语义的落点还在：labels 列在，且默认是空对象（存量行天然合法）。
		require.True(t, relationColumnExists(t, db, "probe_rules", "labels"),
			"0013 之后 labels 必须是**唯一**的 label 真值源")
		var def string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT column_default FROM information_schema.columns
			  WHERE table_schema = 'public' AND table_name = 'probe_rules' AND column_name = 'labels'`).
			Scan(&def))
		require.Equal(t, "'{}'::jsonb", def)

		// head 快照是 generator 产物（`go run ./internal/db/migrate/gen/cmd -snapshot-head`），
		// 这里只能比、不能改。
		got, err := Inspect(ctx, db)
		require.NoError(t, err)
		want, err := Snapshot(headSnapshotTag(t))
		require.NoError(t, err)
		require.Equal(t, want.Static, got.Static,
			"head 快照必须与空库跑到 head 的 catalog 逐字节相等（重跑生成器）")
	})

	t.Run("down 在合法大阈值上仍能复原（numeric 空间钳制）", func(t *testing.T) {
		db := newEmptyDB(t)
		// 12 = 0011 contract + 0012 expand：此刻阈值列与 labels 同时存在。
		_, err := Up(ctx, db, UpOptions{Target: 12, AllowContract: true})
		require.NoError(t, err)

		// label 契约对阈值**没有上界**（只有 ≥1），所以 1e11 是一个合法声明；而 0010 的
		// CHECK 只接受 1..100 ⇒ down 必须在 numeric 空间钳制。
		execScript(t, db, `
INSERT INTO public.probe_rules (owner_uid, name, model, prompt, interval_s, kind, degraded_threshold, labels)
VALUES (0, 'huge-label', 'm', 'p', 60, 'answer', 3,
        '{"probe.quality":{"value":"degraded","when":{"min_consecutive_answer_failures":100000000000}}}'::jsonb);
`)
		_, err = Up(ctx, db, UpOptions{AllowContract: true})
		require.NoError(t, err, "0013 必须能删掉带存量数据的列")

		// head 是 29：先回滚 0029（人工订单凭证）、0028（账号重新接入）、0027（收银台截止时间）、0026（流式观测）、0025（账号出口）、0024（契约步）、
		// 0023/0022/0021/0020/0019/0018/0017/0016/0015/0014 十条 contract 之后的 expand
		// （0016 是纯数据迁移、0022 只删自己建的索引、0023 只删自己建的表/列、其余只删
		// 自己建的索引/列/表，与本用例无关），才轮到 0013 的 down 面对
		// 「label 阈值 = 1e11」这个合法输入。
		for _, want := range []int64{29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14} {
			rolledExpand, err := Down(ctx, db, DownOptions{AllowDestructive: true})
			require.NoError(t, err)
			require.Len(t, rolledExpand.Rolled, 1)
			require.Equal(t, want, rolledExpand.Rolled[0].Version)
		}

		rolled, err := Down(ctx, db, DownOptions{AllowDestructive: true})
		require.NoError(t, err,
			"down 不得在合法大阈值上炸：先转 int 再钳制会 `integer out of range`，整条回滚失败")
		require.Len(t, rolled.Rolled, 1)
		require.Equal(t, int64(13), rolled.Rolled[0].Version)

		var threshold int
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT degraded_threshold FROM public.probe_rules WHERE name = 'huge-label'`).Scan(&threshold))
		require.Equal(t, 100, threshold, "1e11 必须被 LEAST 钳到 100（0010 的上界）")
		var chkBack bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'probe_rules_degraded_threshold_chk')`).
			Scan(&chkBack))
		require.True(t, chkBack, "down 必须重建 0010 的双向 CHECK")

		// 再升回去：contract 可重复执行（回滚后的库能重新前进到 head）。
		_, err = Up(ctx, db, UpOptions{AllowContract: true})
		require.NoError(t, err)
		var back string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT labels::text FROM public.probe_rules WHERE name = 'huge-label'`).Scan(&back))
		require.JSONEq(t,
			`{"probe.quality":{"value":"degraded","when":{"min_consecutive_answer_failures":100000000000}}}`,
			back, "up 只删列：labels 是数据面，不得被 contract 改写")
	})
}

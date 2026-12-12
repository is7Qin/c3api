// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// requireAllMarked 结算标记守卫的直接单测（spec 2026-12-12-org-shared-balance §3 K7：
// 两车道共用唯一实现，P3 的 org 车道复用同一守卫）。
//
// # 为什么必须有本单测（momus M6 缺测）
//
// `marked != batch` 改成 `marked < batch` 在**所有可达生产输入**上与原文同义：batch
// CTE 是 usage_logs 上无 JOIN 的 `SELECT id …`（id 唯一），marked 是同一语句里
// `UPDATE … WHERE l.id = b.id AND NOT l.billed RETURNING l.id` 的行数 ⇒ marked ≤ batch
// 构造性成立，`marked > batch` 不可达。所以任何行为测试都不可能让这条变异变红——
// momus 实测 `internal/repository` 全包 366.5s 零红。判据「精确相等」（而不是「不少于」）
// 只能在这里按函数语义钉住：P3 org 车道若复制守卫时把判据写成 `<`，本用例即红。
//
// 可达分支 `marked < batch`（EPQ 重评时他方消费者抢先标记）的行为证据在
// pg_settle_lane_payer_test.go / pg_billing_cursor_test.go 的并发用例；本文件只钉
// 函数的三格真值表与错误包装语义。

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRequireAllMarked 表驱动三格 + 错误语义：
//   - marked == batch ⇒ nil（唯一放行格）；
//   - marked < batch ⇒ 包装 errConcurrentMark（真实的并发抢标分支）；
//   - marked > batch ⇒ 同样报错：守卫的判据是「精确相等」而非「不少于」，
//     marked > batch 说明语句契约破坏（同一 id 被 UPDATE 返回两次 = CTE 基数假设
//     失效），绝不能当成功放过——整事务回滚、下周期重放才是安全缺省。
//
// 包装语义断言两条（settleBatch 的失败闭合依赖它们）：
//   - `errors.Is(err, errConcurrentMark)` 必须成立——否则至多一次重放路径静默失效；
//   - 文案必须带 `marked <实际>/<批量>` 计数——运维据此定位并发窗口。
//
// 变异验证：把 requireAllMarked 的 `marked != batch` 改成 `marked < batch` ⇒
// 「多于取批」格返回 nil ⇒ 本用例红。
func TestRequireAllMarked(t *testing.T) {
	for _, c := range []struct {
		name          string
		batch, marked int64
		wantErr       bool
	}{
		{"相等：批量100 标记100 ⇒ 放行", 100, 100, false},
		{"相等：单行批次 ⇒ 放行", 1, 1, false},
		{"相等：零行批次 ⇒ 放行", 0, 0, false},
		{"少于：并发抢标标记99/100 ⇒ errConcurrentMark", 100, 99, true},
		{"少于：整批被抢标标记0/100 ⇒ errConcurrentMark", 100, 0, true},
		{"多于：判据是精确相等，101/100 不得放过", 100, 101, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := requireAllMarked(c.batch, c.marked)
			if !c.wantErr {
				require.NoError(t, err, "marked == batch 必须放行（结算正常提交）")
				return
			}
			require.Error(t, err, "marked != batch 必须报错（整事务回滚、下周期重放）")
			// 错误身份：settleBatch 用 errors.Is 认出 errConcurrentMark 并至多重放一次。
			require.ErrorIs(t, err, errConcurrentMark,
				"错误必须是 errConcurrentMark 的包装——换成自定义错误会让并发重放路径静默失效")
			require.Contains(t, err.Error(), errConcurrentMark.Error(),
				"包装必须保留哨兵文案（errors.Is 成立但文案需可检索）")
			// 计数语义：失败信息必须同时给出实际标记数与取批数。
			require.Contains(t, err.Error(), fmt.Sprintf("marked %d/%d rows", c.marked, c.batch),
				"包装必须带 marked/批量 计数语义（运维据此定位并发窗口）")
		})
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 订阅写面的 **23505 vs 23503** 区分（评审 B 的 L8）。
//
// `subscriptionWriteErr` 把两种约束违反都归一成 `ErrConflict`（对用户面都是 409），
// 但后台 sweep 的处置完全不同：`orders_one_pending_segment` 的唯一冲突是**可预期
// 失败**（Warn + 本轮跳过），外键竞态是**真实失败**（计 `Failures` + `last_error`）。
// 判据只能落在 SQLSTATE 上，因此这里钉两件事：
//  1. `IsUniqueViolation` 只认 23505（含被包装的错误链）；
//  2. `subscriptionWriteErr` 归一化时**保留**原始 PG 错误（`%w`），否则判据永远拿不到
//     SQLSTATE（service 的 `pendingSlotConflictErr` 依赖它）。

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestIsUniqueViolation(t *testing.T) {
	pgErr := func(code string) *pgconn.PgError { return &pgconn.PgError{Code: code} }

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"裸 23505", pgErr("23505"), true},
		{"包装后的 23505（service 侧真正看到的形状）",
			fmt.Errorf("%w: create subscription order: %w", ErrConflict, pgErr("23505")), true},
		{"23503 外键违规不是唯一冲突", pgErr("23503"), false},
		{"其它 SQLSTATE（序列化失败）", pgErr("40001"), false},
		{"裸哨兵（没有 PG 错误）", fmt.Errorf("%w: conflict", ErrConflict), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsUniqueViolation(tc.err))
		})
	}

	// 归一化不丢链：`subscriptionWriteErr` 必须保持 errors.Is(ErrConflict) 与
	// IsUniqueViolation 同时成立——这正是 service 能既映射 409 又区分预期冲突的前提。
	folded := subscriptionWriteErr("create subscription order", pgErr("23505"))
	require.ErrorIs(t, folded, ErrConflict, "23505 仍要归一成 409 的判据")
	require.True(t, IsUniqueViolation(folded), "归一化之后仍要能判出 23505")

	fk := subscriptionWriteErr("create subscription order", pgErr("23503"))
	require.ErrorIs(t, fk, ErrConflict)
	require.False(t, IsUniqueViolation(fk), "外键违规不得被当成唯一冲突")
}

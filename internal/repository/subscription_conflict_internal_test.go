// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 订阅写面的 **23505 vs 23503** 区分（评审 B 的 L8）。
//
// `subscriptionWriteErr` 把两种约束违反都归一成 `ErrConflict`（对用户面都是 409），
// 但后台 sweep 的处置完全不同：`orders_one_pending_segment` 的唯一冲突是**可预期
// 失败**（Warn + 本轮跳过），外键竞态是**真实失败**（计 `Failures` + `last_error`）。
// 判据只能落在 SQLSTATE 上，因此这里钉三件事：
//  1. `IsUniqueViolation` 只认 23505（含被包装的错误链）；
//  2. `subscriptionWriteErr` 归一化时**保留**原始 PG 错误（`conflictError.cause`），
//     否则判据永远拿不到 SQLSTATE（service 的 `pendingSlotConflictErr` 依赖它）；
//  3. 归一化后的**文案**只有 curated detail——PG 主消息与约束名不得进 409 响应体
//     （评审 B2；`httpface` 对 `ErrConflict` 直接写 `err.Error()`）。

import (
	"errors"
	"fmt"
	"strings"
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
		{"打包两层 %w 的深链（历史形状，必须仍能走通）",
			fmt.Errorf("%w: create subscription order: %w", ErrConflict, pgErr("23505")), true},
		{"归一化后的真实形状（conflictError 的多值 Unwrap）",
			&conflictError{what: "create subscription order", cause: pgErr("23505")}, true},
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

// TestSubscriptionConflictErrorKeepsPGOffTheClient 钉住 409 的**客户端文案**：
// 归一化后 `err.Error()` 只能带 curated 的 what，PG 主消息与约束名只留在错误链上
// （日志/诊断用）。判据按 service 的真实剥法取——`mapRepoErrCore` 正是
// `TrimPrefix(err.Error(), ErrConflict.Error()+": ")`，`httpface` 再把结果写进 409 body。
func TestSubscriptionConflictErrorKeepsPGOffTheClient(t *testing.T) {
	pgErr := &pgconn.PgError{
		Code:           "23505",
		Message:        `duplicate key value violates unique constraint "orders_one_pending_segment"`,
		ConstraintName: "orders_one_pending_segment",
	}
	folded := subscriptionWriteErr("create subscription order", pgErr)

	// 与 service 的剥法逐字一致：剩下的就是客户端看到的 detail。
	detail := strings.TrimPrefix(folded.Error(), ErrConflict.Error()+": ")
	require.Equal(t, "create subscription order", detail,
		"409 body 只带 curated detail（service 的 mapRepoErrCore 就是这么剥前缀的）")
	require.NotContains(t, folded.Error(), "duplicate key", "PG 主消息不得进 409 响应体")
	require.NotContains(t, folded.Error(), "orders_one_pending_segment", "库内约束名不得进 409 响应体")

	// 链上两条都在：哨兵给 409 分类，原始 PG 错误给 SQLSTATE / 约束名（日志、诊断）。
	require.ErrorIs(t, folded, ErrConflict)
	require.True(t, IsUniqueViolation(folded))
	var got *pgconn.PgError
	require.True(t, errors.As(folded, &got), "原始 PG 错误必须留在链上")
	require.Equal(t, "23505", got.Code)
	require.Equal(t, "orders_one_pending_segment", got.ConstraintName,
		"诊断信息（约束名）在链上可得，只是不进客户端文案")

	// 非约束违反的错误语义不变：仍是 what + 原始错误（与归一化前一致）。
	other := subscriptionWriteErr("create subscription order", errors.New("connection reset"))
	require.Equal(t, "create subscription order: connection reset", other.Error())
	require.NotErrorIs(t, other, ErrConflict)
}

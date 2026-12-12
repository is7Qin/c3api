// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// stat_ttft_exact.go 实体级 TTFT 精确分位（唯一读 usage_logs 的统计**查询**；
// P1–P4 冻结契约）。
//
// 单独成文件是 K15 门禁的形状要求（TestStatsSurfacesIgnoreUsageLogs）：统计面**报表**
// 查询一律只读聚合桶，而 TTFT 精确分位（`KindTTFTExact` / `/stats/ttft` 实体分支与
// `/api/user/stats/ttft`）自 P1–P4 起就是 `percentile_cont` 直算明细——它属于 spec
// K15 明示的「存量豁免」：P5 不动它的语义，但豁免范围**收在一个文件里**，否则同文件
// 的趋势/排行查询会跟着被豁免掉，门禁形同虚设。

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// StatsTTFTExact 实体级 TTFT 分位数精确值（usage_logs percentile_cont 下推；
// /stats/ttft 带实体过滤分支 + 用户面 self 过滤共用）。spec §4 SQL 形状补
// sum(ttft_ms) 一列——TTFTSummary.AvgMS 需要总量（percentile_cont 不给 avg），
// 其余列序照抄。空集：percentile_cont/max 返回 NULL、count=0 → Go 侧归零值
// 结构（SQL 不加 COALESCE，保语义清晰）；Source 恒标 "exact"（空窗判空以
// Count 为准）。
func (r *StatRepo) StatsTTFTExact(ctx context.Context, from, to time.Time, entityType string, entityID int64, model string) (*domain.TTFTSummary, error) {
	if r.pool == nil {
		return nil, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot query ttft exact")
	}
	col, ok := statEntityCols[entityType]
	if !ok {
		return nil, fmt.Errorf("stat repo: StatsTTFTExact: unknown entity type %q", entityType)
	}
	sql := `SELECT percentile_cont(ARRAY[0.5, 0.95, 0.99]) WITHIN GROUP (ORDER BY ttft_ms),
	count(ttft_ms), COALESCE(sum(ttft_ms), 0)::bigint, max(ttft_ms)
FROM "usage_logs"
WHERE "created_at" >= $1 AND "created_at" < $2 AND "ttft_ms" IS NOT NULL AND "` + col + `" = $3`
	args := []any{from, to, entityID}
	if model != "" {
		sql += ` AND "model" = $4`
		args = append(args, model)
	}
	var (
		pp    []float64
		count int64
		total int64
		maxMS *int64
	)
	if err := r.pool.QueryRow(ctx, sql, args...).Scan(&pp, &count, &total, &maxMS); err != nil {
		return nil, err
	}
	s := &domain.TTFTSummary{Source: "exact"}
	if count == 0 || len(pp) < 3 { // 空集 NULL → pp nil（零值结构）
		return s, nil
	}
	s.Count = count
	s.AvgMS = roundDivMS(total, count)
	s.P50MS = int64(math.Round(pp[0]))
	s.P95MS = int64(math.Round(pp[1]))
	s.P99MS = int64(math.Round(pp[2]))
	if maxMS != nil {
		s.MaxMS = *maxMS
	}
	return s, nil
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"fmt"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
)

// 价格表结构约束引导（与分区引导同生命周期：ent migrate 不承载 CHECK，
// 由幂等 DDL 独占建约束——裁决 2026-08-24，Atlas 注解路线在"每测试 DROP+
// 重建 schema"模式下引发间歇性迁移污染，弃用）。

const priceVariantsEffectCheckDDL = `DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'price_variants_effect_at_least_one') THEN
    ALTER TABLE price_variants DROP CONSTRAINT price_variants_effect_at_least_one;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'price_variants_effect_at_least_one_v2') THEN
    ALTER TABLE price_variants ADD CONSTRAINT price_variants_effect_at_least_one_v2
      CHECK (mult_bp IS NOT NULL OR set_input_per_m IS NOT NULL OR set_output_per_m IS NOT NULL OR set_cache_read_per_m IS NOT NULL OR set_cache_creation_per_m IS NOT NULL OR set_price_per_call IS NOT NULL OR set_img_in_tok_per_m IS NOT NULL OR set_img_out_tok_per_m IS NOT NULL OR set_price_per_image IS NOT NULL);
  END IF;
END $$;`

// EnsurePriceVariantsEffectCheck 幂等补齐 price_variants 效果字段至少一非空
// 约束（spec 变体必须携带至少一种效果——mult_bp 或 set_input/set_output）。
// 服务层 ReplacePriceVariants 已做同语义校验；此约束兜底 litellm 直写路径与
// 手工 DDL。启动即执行，失败 fatal（与分区引导同级）。
func (r *PartitionRepo) EnsurePriceVariantsEffectCheck(ctx context.Context) error {
	return r.execDDLTolerateRace(ctx, priceVariantsEffectCheckDDL)
}

const codexSearchSeedDDL = `INSERT INTO price_entries (model, mode, price_per_call, source, created_at, updated_at)
VALUES ('codex-search', 'call', 10000000, 'manual', NOW(), NOW())
ON CONFLICT (model) DO NOTHING;`

// EnsureCodexSearchSeed 幂等种子：model='codex-search', mode='call',
// price_per_call=10000000（10,000,000 单位 = $0.01/次；单位 = 1e-9 USD），
// source='manual'。litellm 同步守卫天然不碰 manual 行；管理员删除后内联兜底仍生效。
//
// 单位变更（spec money-unit-scale）必须同批改这里：空库首启的种子行若仍是旧
// 单位，`codex-search` 会按 1/10000 的价格计费（迁移 0016 只缩放存量行）。
func (r *PartitionRepo) EnsureCodexSearchSeed(ctx context.Context) error {
	return r.execDDLTolerateRace(ctx, codexSearchSeedDDL)
}

// --- 宿主（hosted）工具调用按次价的幂等种子（spec 2026-11-29
// hosted-tool-call-billing §4.7） ---
//
// 三行 `mode='call'` / `source='manual'`，`ON CONFLICT (model) DO NOTHING`：
// 已存在的行（无论来源）**一律不覆盖**——运营/运维手改的价永远优先。litellm
// 同步守卫（`WHERE source != 'manual'`）天然不碰这三行。
//
// 取值来源 = domain 的三个默认价常量（唯一来源，此处不写第二份字面量）。
var toolCallSeedsDDL = fmt.Sprintf(`INSERT INTO price_entries (model, mode, price_per_call, source, created_at, updated_at)
VALUES ('%s', 'call', %d, 'manual', NOW(), NOW()),
       ('%s', 'call', %d, 'manual', NOW(), NOW()),
       ('%s', 'call', %d, 'manual', NOW(), NOW())
ON CONFLICT (model) DO NOTHING;`,
	domain.ToolPriceKeyWebSearch, domain.DefaultWebSearchToolCallPriceMillis,
	domain.ToolPriceKeyFileSearch, domain.DefaultFileSearchToolCallPriceMillis,
	domain.ToolPriceKeyWebFetch, domain.DefaultWebFetchToolCallPriceMillis,
)

// toolCallSeedsReadbackSQL 读回三个保留键的当前行（字面量 IN——不引数组参数，
// 与 NULLABLE/枚举列零类型协商）。缺行不可能出现在成功 INSERT 之后。
const toolCallSeedsReadbackSQL = `SELECT model, mode, price_per_call, source
FROM price_entries
WHERE model IN ('web_search', 'file_search', 'web_fetch')
ORDER BY model`

// 种子异常告警前缀（组合根只打固定文案 + 键名，绝不打印价格值）。
const (
	// toolSeedWarnForeignSource 保留键被非 manual 行占用（litellm 同步/手工写入）
	// ⇒ 该键按占用行的价计费（mode=call 才生效）。
	toolSeedWarnForeignSource = "non_manual_source:"
	// toolSeedWarnBadManualMode manual 行但 mode≠call 或 price_per_call IS NULL
	// ⇒ 运行期按「无价」（该分量 0、快照 NULL），不 fatal。
	toolSeedWarnBadManualMode = "manual_row_not_call_mode_or_null_price:"
)

// EnsureToolCallPriceSeeds 幂等种下三行宿主工具按次价并读回校验（R3.2）：
//   - DDL 失败（含竞态容忍后仍失败）→ error（组合根 fatal）；
//   - 读回校验异常 → warnings（组合根按固定文案 WARN，每进程启动最多 3 条）；
//   - 行缺失/价格 NULL 不 fatal：运行期按「无价」走 0 分量 + 快照 NULL（R3.1）。
//
// warnings 每条形如 `<前缀>:<键名>`（前缀是固定文稿，见上方两个常量）。
func (r *PartitionRepo) EnsureToolCallPriceSeeds(ctx context.Context) ([]string, error) {
	if err := r.execDDLTolerateRace(ctx, toolCallSeedsDDL); err != nil {
		return nil, err
	}
	return r.verifyToolCallPriceSeeds(ctx)
}

// verifyToolCallPriceSeeds 读回校验三行（R3.2）：source='manual' 且
// mode='call' 且价格非 NULL → OK。
func (r *PartitionRepo) verifyToolCallPriceSeeds(ctx context.Context) ([]string, error) {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, toolCallSeedsReadbackSQL, []any{}, rows); err != nil {
		return nil, fmt.Errorf("tool call price seed readback: %w", err)
	}
	defer rows.Close()
	var warnings []string
	for rows.Next() {
		var (
			model, mode, source string
			price               *int64
		)
		if err := rows.Scan(&model, &mode, &price, &source); err != nil {
			return nil, fmt.Errorf("tool call price seed readback: %w", err)
		}
		switch {
		case source != string(domain.PricingSourceManual):
			warnings = append(warnings, toolSeedWarnForeignSource+model)
		case domain.PriceMode(mode) != domain.PriceModeCall || price == nil:
			warnings = append(warnings, toolSeedWarnBadManualMode+model)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tool call price seed readback: %w", err)
	}
	return warnings, nil
}

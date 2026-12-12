// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package schema

import (
	"encoding/json"
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
)

// PriceEntry 统一价格条目：每模型一行，mode 声明主计费方式但价格分量跨模式可选配
// （token 行可携带 image/call 分量治视觉旁路归零盲区，见 spec D-P1）。
type PriceEntry struct{ ent.Schema }

func (PriceEntry) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id"),
		field.String("model").Unique(),
		field.Enum("mode").Values("token", "call", "image"),
		field.Int64("input_per_m").Optional().Nillable(),
		field.Int64("output_per_m").Optional().Nillable(),
		field.Int64("cache_read_per_m").Optional().Nillable(),
		field.Int64("cache_write_per_m").Optional().Nillable(),
		// cache_write_1h_per_m：Anthropic 缓存写入 1h TTL 单价（单位/1M tokens，
		// spec 2026-12-01-cache-ttl-billing R2.1）。5m 写入用 cache_write_per_m（基础
		// 输入价 ×1.25）、1h 写入用本列（×2）。NULL = 价表未发布 1h 价（成本按 5m 价
		// 回退）；0 = 手工价显式免费（不触发回退）。
		// ⚠ 物理列由 0014_price_cache_ttl ADD COLUMN 建立，不进 0001 baseline（登记在
		// repository.PostBaselineColumns）；本列**不**参与 PriceVariant/分组覆盖（N4）。
		field.Int64("cache_write_1h_per_m").Optional().Nillable(),
		field.Int64("price_per_call").Optional().Nillable(),
		field.Int64("img_in_tok_per_m").Optional().Nillable(),
		field.Int64("img_out_tok_per_m").Optional().Nillable(),
		field.Int64("price_per_image").Optional().Nillable(),
		field.String("provider").Optional().Nillable(),
		field.Int64("max_input_tokens").Optional().Nillable(),
		field.Int64("max_output_tokens").Optional().Nillable(),
		field.Bool("supports_prompt_caching").Optional().Nillable(),
		field.JSON("raw", json.RawMessage{}).Optional(),
		field.Enum("source").Values("litellm", "manual").Default("manual"),
		field.Time("created_at").Default(time.Now),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/priceentry"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// PriceEntryRepo 统一价格条目持久化。
type PriceEntryRepo struct {
	client *ent.Client
	driver dialect.Driver
}

func (r *PriceEntryRepo) UpsertFromLiteLLM(ctx context.Context, rows []*domain.PriceEntry) (int, error) {
	now := time.Now()
	exec := func(ctx context.Context, start, end int) (int, error) {
		return r.upsertLitellmBatch(ctx, rows[start:end], now)
	}
	return litellmUpsertBatches(ctx, len(rows), "price_entry",
		litellmUpsertOpts{BatchSize: litellmBatchSize, Retries: litellmUpsertRetries, Backoff: litellmUpsertBackoff}, exec)
}

func (r *PriceEntryRepo) upsertLitellmBatch(ctx context.Context, batch []*domain.PriceEntry, now time.Time) (int, error) {
	sort.SliceStable(batch, func(i, j int) bool { return batch[i].Model < batch[j].Model })
	insertCols := []string{
		priceentry.FieldModel, priceentry.FieldMode,
		priceentry.FieldInputPerM, priceentry.FieldOutputPerM, priceentry.FieldCacheReadPerM, priceentry.FieldCacheWritePerM, priceentry.FieldCacheWrite1hPerM,
		priceentry.FieldPricePerCall,
		priceentry.FieldImgInTokPerM, priceentry.FieldImgOutTokPerM, priceentry.FieldPricePerImage,
		priceentry.FieldProvider, priceentry.FieldMaxInputTokens, priceentry.FieldMaxOutputTokens, priceentry.FieldSupportsPromptCaching, priceentry.FieldRaw, priceentry.FieldSource, priceentry.FieldCreatedAt, priceentry.FieldUpdatedAt,
	}
	updateCols := []string{
		priceentry.FieldMode,
		priceentry.FieldInputPerM, priceentry.FieldOutputPerM, priceentry.FieldCacheReadPerM, priceentry.FieldCacheWritePerM, priceentry.FieldCacheWrite1hPerM,
		priceentry.FieldPricePerCall,
		priceentry.FieldImgInTokPerM, priceentry.FieldImgOutTokPerM, priceentry.FieldPricePerImage,
		priceentry.FieldProvider, priceentry.FieldMaxInputTokens, priceentry.FieldMaxOutputTokens, priceentry.FieldSupportsPromptCaching, priceentry.FieldRaw, priceentry.FieldUpdatedAt,
	}
	// colsPerRow 与 insertCols 长度同步（18→19 是 cache_write_1h_per_m）；
	// `::jsonb` 的列序也随之后移（raw 从第 15 列变成第 16 列）。
	const colsPerRow = 19
	var buf strings.Builder
	buf.WriteString("INSERT INTO " + priceentry.Table + " (" + strings.Join(insertCols, ", ") + ") VALUES ")
	args := make([]any, 0, len(batch)*colsPerRow)
	for i, p := range batch {
		if i > 0 {
			buf.WriteString(", ")
		}
		n := i * colsPerRow
		buf.WriteString("(")
		for c := 1; c <= colsPerRow; c++ {
			if c > 1 {
				buf.WriteString(", ")
			}
			if c == 16 {
				fmt.Fprintf(&buf, "$%d::jsonb", n+c)
			} else {
				fmt.Fprintf(&buf, "$%d", n+c)
			}
		}
		buf.WriteString(")")
		var in, out, cr, cw, cw1h, ppc, imgIn, imgOut, pimg, provider, maxIn, maxOut, spc, raw any
		if p.InputPerM != nil {
			in = *p.InputPerM
		}
		if p.OutputPerM != nil {
			out = *p.OutputPerM
		}
		if p.CacheReadPerM != nil {
			cr = *p.CacheReadPerM
		}
		if p.CacheWritePerM != nil {
			cw = *p.CacheWritePerM
		}
		if p.CacheWrite1hPerM != nil {
			cw1h = *p.CacheWrite1hPerM
		}
		if p.PricePerCall != nil {
			ppc = *p.PricePerCall
		}
		if p.ImgInTokPerM != nil {
			imgIn = *p.ImgInTokPerM
		}
		if p.ImgOutTokPerM != nil {
			imgOut = *p.ImgOutTokPerM
		}
		if p.PricePerImage != nil {
			pimg = *p.PricePerImage
		}
		if p.Provider != nil {
			provider = *p.Provider
		}
		if p.MaxInputTokens != nil {
			maxIn = *p.MaxInputTokens
		}
		if p.MaxOutputTokens != nil {
			maxOut = *p.MaxOutputTokens
		}
		if p.SupportsPromptCaching != nil {
			spc = *p.SupportsPromptCaching
		}
		if len(p.Raw) > 0 {
			raw = string(p.Raw)
		}
		args = append(args, p.Model, string(p.Mode), in, out, cr, cw, cw1h, ppc, imgIn, imgOut, pimg, provider, maxIn, maxOut, spc, raw, string(domain.PricingSourceLitellm), now, now)
	}
	buf.WriteString(" ON CONFLICT (" + priceentry.FieldModel + ") DO UPDATE SET ")
	for i, col := range updateCols {
		if i > 0 {
			buf.WriteString(", ")
		}
		buf.WriteString(col + " = EXCLUDED." + col)
	}
	buf.WriteString(" WHERE " + priceentry.Table + ".source != '" + string(domain.PricingSourceManual) + "'")
	tx, err := r.driver.Tx(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var res sql.Result
	if err := tx.Exec(ctx, buf.String(), args, &res); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// PriceEntryManual 手动设价入参。
//
// R1-c：canonical 在 internal/inputmodel；为何必须是别名（而非新定义）见 inputmodel_identity.go。
type PriceEntryManual = inputmodel.PriceEntryManual

func (r *PriceEntryRepo) UpsertManual(ctx context.Context, m *PriceEntryManual) (*domain.PriceEntry, error) {
	if m.Model == "" {
		return nil, fmt.Errorf("price_entry: model is required")
	}
	// check existence for insert vs update path? Use ent upsert.
	_, err := r.client.PriceEntry.Create().
		SetModel(m.Model).SetMode(priceentry.Mode(m.Mode)).
		SetNillableInputPerM(m.InputPerM).SetNillableOutputPerM(m.OutputPerM).
		SetNillableCacheReadPerM(m.CacheReadPerM).SetNillableCacheWritePerM(m.CacheWritePerM).
		SetNillableCacheWrite1hPerM(m.CacheWrite1hPerM).
		SetNillablePricePerCall(m.PricePerCall).
		SetNillableImgInTokPerM(m.ImgInTokPerM).SetNillableImgOutTokPerM(m.ImgOutTokPerM).
		SetNillablePricePerImage(m.PricePerImage).
		SetSource(priceentry.SourceManual).
		OnConflictColumns(priceentry.FieldModel).
		Update(func(u *ent.PriceEntryUpsert) {
			u.SetMode(priceentry.Mode(m.Mode)).SetSource(priceentry.SourceManual).SetUpdatedAt(time.Now())
			if m.InputPerM != nil {
				u.SetInputPerM(*m.InputPerM)
			} else {
				u.ClearInputPerM()
			}
			if m.OutputPerM != nil {
				u.SetOutputPerM(*m.OutputPerM)
			} else {
				u.ClearOutputPerM()
			}
			if m.CacheReadPerM != nil {
				u.SetCacheReadPerM(*m.CacheReadPerM)
			} else {
				u.ClearCacheReadPerM()
			}
			if m.CacheWritePerM != nil {
				u.SetCacheWritePerM(*m.CacheWritePerM)
			} else {
				u.ClearCacheWritePerM()
			}
			// 1h 缓存写价是独立分量：nil = 清空（回退 5m 价），非 nil 0 = 显式免费。
			// 与其余 8 分量的 Set/Clear 语义逐字同款（spec 2026-12-01-cache-ttl-billing R2.5）。
			if m.CacheWrite1hPerM != nil {
				u.SetCacheWrite1hPerM(*m.CacheWrite1hPerM)
			} else {
				u.ClearCacheWrite1hPerM()
			}
			if m.PricePerCall != nil {
				u.SetPricePerCall(*m.PricePerCall)
			} else {
				u.ClearPricePerCall()
			}
			if m.ImgInTokPerM != nil {
				u.SetImgInTokPerM(*m.ImgInTokPerM)
			} else {
				u.ClearImgInTokPerM()
			}
			if m.ImgOutTokPerM != nil {
				u.SetImgOutTokPerM(*m.ImgOutTokPerM)
			} else {
				u.ClearImgOutTokPerM()
			}
			if m.PricePerImage != nil {
				u.SetPricePerImage(*m.PricePerImage)
			} else {
				u.ClearPricePerImage()
			}
			u.ClearProvider().ClearRaw().ClearMaxInputTokens().ClearMaxOutputTokens().ClearSupportsPromptCaching()
		}).ID(ctx)
	if err != nil {
		return nil, err
	}
	return r.GetPriceEntry(ctx, m.Model)
}

func (r *PriceEntryRepo) DeleteManual(ctx context.Context, model string) error {
	n, err := r.client.PriceEntry.Delete().Where(priceentry.ModelEQ(model), priceentry.SourceEQ(priceentry.SourceManual)).Exec(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		exists, err := r.client.PriceEntry.Query().Where(priceentry.ModelEQ(model)).Exist(ctx)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("%w: model=%q source=litellm (manual price only)", ErrConflict, model)
		}
		return fmt.Errorf("%w: model=%q", ErrNotFound, model)
	}
	return nil
}

// priceEntryRelevanceOrder 按匹配度排序价格条目（/api/admin/prices 的 sort=relevance），
// 阶梯与并列规则：
//
//	0 精确      lower(model) = lower(term)
//	1 前缀      strpos(lower(model), lower(term)) = 1
//	2 段边界    首次命中位置 > 1 且前一字符 ∈ / - _ : . 空格
//	3 其它子串
//
// 档位由 strpos 的**首次**出现位置判定（不做「最优命中扫描」，那会让档位依赖未定义
// 的扫描顺序）。同档并列按 length(model) 升序、再 model 升序；`price_entries.model`
// 有唯一约束 ⇒ 这是确定全序，`offset` 翻页每次拿到同一份顺序（最后那级 model 升序
// 的方向仍由库 collation 决定，但**唯一性**保证不存在并列，翻页不串行）。
//
// 挂载点必须是 Selector.OrderExpr(entsql.ExprFunc(...))。**不要**换成同名的
// Selector.OrderExprFunc：它走 Dialect(...).Expr(f)，而 ent v0.14.6 的
// dialect/sql/builder.go:3400 是 `Expr(d.String(f))`——String(f) 用全新计数器只回
// 文本，args 全丢，会渲染出没有实参的 $1..$4。term 只经 b.Arg 参数绑定（重复绑定，
// term 在四个谓词里各出现一次），绝不拼进 SQL 文本。
func priceEntryRelevanceOrder(term string) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		s.OrderExpr(entsql.ExprFunc(func(b *entsql.Builder) {
			lowerModel := func() { b.WriteString("lower(").Ident(priceentry.FieldModel).WriteString(")") }
			b.WriteString("CASE WHEN ")
			lowerModel()
			b.WriteString(" = lower(").Arg(term).WriteString(") THEN 0")
			b.WriteString(" WHEN strpos(")
			lowerModel()
			b.WriteString(", lower(").Arg(term).WriteString(")) = 1 THEN 1")
			b.WriteString(" WHEN strpos(")
			lowerModel()
			b.WriteString(", lower(").Arg(term).WriteString(")) > 1 AND substr(")
			lowerModel()
			b.WriteString(", strpos(")
			lowerModel()
			b.WriteString(", lower(").Arg(term).WriteString(")) - 1, 1)")
			b.WriteString(" IN ('/','-','_',':','.',' ') THEN 2 ELSE 3 END")
		}))
		s.OrderExpr(entsql.ExprFunc(func(b *entsql.Builder) {
			b.WriteString("length(").Ident(priceentry.FieldModel).WriteString(")")
		}))
		s.OrderBy(priceentry.FieldModel)
	}
}

func (r *PriceEntryRepo) ListPriceEntries(ctx context.Context, q ListQuery, source *domain.PricingSource, mode *domain.PriceMode, provider *string, model string) ([]*domain.PriceEntry, int64, error) {
	// 排序解析前移到任何查询之前：非法 sort 不再先白跑一次 count，且 relevance
	// 的空词校验一定发生在 Count/All 之前（双保险——service 也会拦，但 repo 是唯一
	// SQL 落点，不依赖调用方是否经过 service）。
	//
	// term 是搜索词的**原值**，阶梯与下面 WHERE 的 ILIKE 吃同一个串（针 = 筛）：trim
	// 只参与「有没有词」的判定，不改写筛选值。若这里 trim 而 WHERE 用原值，带首尾
	// 空格的词就会出现「筛的是 A、排的是 B」——同一个入参不该有两份口径。
	term := model
	var order func(*entsql.Selector)
	if q.Sort == "relevance" {
		if strings.TrimSpace(term) == "" {
			return nil, 0, fmt.Errorf("%w: relevance requires a model term", ErrInvalidSort)
		}
		order = priceEntryRelevanceOrder(term)
	} else {
		var err error
		order, err = sortOrder(q, priceEntrySortFields)
		if err != nil {
			return nil, 0, err
		}
	}
	pred := r.client.PriceEntry.Query()
	if source != nil {
		pred = pred.Where(priceentry.SourceEQ(priceentry.Source(*source)))
	}
	if mode != nil {
		pred = pred.Where(priceentry.ModeEQ(priceentry.Mode(*mode)))
	}
	if provider != nil {
		pred = pred.Where(priceentry.ProviderEQ(*provider))
	}
	if term != "" {
		pred = pred.Where(priceentry.ModelContainsFold(term))
	}
	total, err := pred.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	rows, err := pred.Order(order).Offset(q.Offset).Limit(q.Limit).All(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := make([]*domain.PriceEntry, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainPriceEntry(row))
	}
	return out, int64(total), nil
}

func (r *PriceEntryRepo) ManualEntryModels(ctx context.Context) ([]string, error) {
	rows, err := r.client.PriceEntry.Query().Where(priceentry.SourceEQ(priceentry.SourceManual)).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, p := range rows {
		out = append(out, p.Model)
	}
	return out, nil
}

func (r *PriceEntryRepo) GetPriceEntry(ctx context.Context, model string) (*domain.PriceEntry, error) {
	row, err := r.client.PriceEntry.Query().Where(priceentry.ModelEQ(model)).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("%w: model=%q", ErrNotFound, model)
		}
		return nil, err
	}
	return toDomainPriceEntry(row), nil
}

func toDomainPriceEntry(p *ent.PriceEntry) *domain.PriceEntry {
	return &domain.PriceEntry{
		ID:                    p.ID,
		Model:                 p.Model,
		Mode:                  domain.PriceMode(p.Mode),
		InputPerM:             p.InputPerM,
		OutputPerM:            p.OutputPerM,
		CacheReadPerM:         p.CacheReadPerM,
		CacheWritePerM:        p.CacheWritePerM,
		CacheWrite1hPerM:      p.CacheWrite1hPerM,
		PricePerCall:          p.PricePerCall,
		ImgInTokPerM:          p.ImgInTokPerM,
		ImgOutTokPerM:         p.ImgOutTokPerM,
		PricePerImage:         p.PricePerImage,
		Provider:              p.Provider,
		MaxInputTokens:        p.MaxInputTokens,
		MaxOutputTokens:       p.MaxOutputTokens,
		SupportsPromptCaching: p.SupportsPromptCaching,
		Raw:                   p.Raw,
		Source:                domain.PricingSource(p.Source),
		CreatedAt:             p.CreatedAt,
		UpdatedAt:             p.UpdatedAt,
	}
}

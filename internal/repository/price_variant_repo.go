// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"fmt"
	"sort"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/priceentry"
	"github.com/is7qin/c3api/internal/ent/pricevariant"
)

type PriceVariantRepo struct {
	client *ent.Client
}

func (r *PriceVariantRepo) UpsertFromLiteLLM(ctx context.Context, variants []*domain.PriceVariant) (int, error) {
	if len(variants) == 0 {
		return 0, nil
	}
	byModel := make(map[string][]*domain.PriceVariant)
	for _, v := range variants {
		byModel[v.Model] = append(byModel[v.Model], v)
	}
	total := 0
	for model, lst := range byModel {
		applied, err := r.replace(ctx, model, lst, true)
		if err != nil {
			return total, err
		}
		if applied {
			total += len(lst)
		}
	}
	return total, nil
}

func (r *PriceVariantRepo) ListByModel(ctx context.Context, model string) ([]*domain.PriceVariant, error) {
	rows, err := r.client.PriceVariant.Query().Where(pricevariant.ModelEQ(model)).Order(ent.Asc(pricevariant.FieldSeq)).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*domain.PriceVariant, 0, len(rows))
	for _, v := range rows {
		out = append(out, toDomainVariant(v))
	}
	return out, nil
}

func (r *PriceVariantRepo) ListAll(ctx context.Context) ([]*domain.PriceVariant, error) {
	rows, err := r.client.PriceVariant.Query().Order(ent.Asc(pricevariant.FieldModel), ent.Asc(pricevariant.FieldSeq)).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*domain.PriceVariant, 0, len(rows))
	for _, v := range rows {
		out = append(out, toDomainVariant(v))
	}
	return out, nil
}

// ReplaceBatch 批量整体替换该模型变体集：删除旧集 + 插入新集（事务）。
func (r *PriceVariantRepo) ReplaceBatch(ctx context.Context, model string, variants []*domain.PriceVariant) ([]*domain.PriceVariant, error) {
	if _, err := r.replace(ctx, model, variants, false); err != nil {
		return nil, err
	}
	return r.ListByModel(ctx, model)
}

func (r *PriceVariantRepo) replace(ctx context.Context, model string, variants []*domain.PriceVariant, imported bool) (bool, error) {
	seqs := make(map[int]bool)
	for _, v := range variants {
		if v.MultBP == nil && v.SetInputPerM == nil && v.SetOutputPerM == nil && v.SetCacheReadPerM == nil && v.SetCacheCreationPerM == nil && v.SetPricePerCall == nil && v.SetImgInTokPerM == nil && v.SetImgOutTokPerM == nil && v.SetPricePerImage == nil {
			return false, fmt.Errorf("variant seq %d: at least one effect required", v.Seq)
		}
		if seqs[v.Seq] {
			return false, fmt.Errorf("duplicate seq %d", v.Seq)
		}
		seqs[v.Seq] = true
	}
	sort.Slice(variants, func(i, j int) bool { return variants[i].Seq < variants[j].Seq })
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if imported {
		// 条目批写后管理员仍可接管：在删写变体的同一事务中锁定并复核来源。
		_, err := tx.PriceEntry.Query().Where(
			priceentry.ModelEQ(model), priceentry.SourceEQ(priceentry.SourceLitellm),
			func(s *entsql.Selector) { s.ForUpdate() },
		).OnlyID(ctx)
		if ent.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	if _, err := tx.PriceVariant.Delete().Where(pricevariant.ModelEQ(model)).Exec(ctx); err != nil {
		return false, err
	}
	for _, v := range variants {
		cre := tx.PriceVariant.Create().SetModel(model).SetSeq(v.Seq)
		if v.ServiceTier != nil {
			cre = cre.SetServiceTier(*v.ServiceTier)
		}
		if v.CtxMin != nil {
			cre = cre.SetCtxMin(*v.CtxMin)
		}
		if v.CtxMax != nil {
			cre = cre.SetCtxMax(*v.CtxMax)
		}
		if v.TimeStart != nil {
			cre = cre.SetTimeStart(*v.TimeStart)
		}
		if v.TimeEnd != nil {
			cre = cre.SetTimeEnd(*v.TimeEnd)
		}
		if v.DowMask != nil {
			cre = cre.SetDowMask(*v.DowMask)
		}
		if v.MultBP != nil {
			cre = cre.SetMultBp(*v.MultBP)
		}
		if v.SetInputPerM != nil {
			cre = cre.SetSetInputPerM(*v.SetInputPerM)
		}
		if v.SetOutputPerM != nil {
			cre = cre.SetSetOutputPerM(*v.SetOutputPerM)
		}
		if v.SetCacheReadPerM != nil {
			cre = cre.SetSetCacheReadPerM(*v.SetCacheReadPerM)
		}
		if v.SetCacheCreationPerM != nil {
			cre = cre.SetSetCacheCreationPerM(*v.SetCacheCreationPerM)
		}
		if v.SetPricePerCall != nil {
			cre = cre.SetSetPricePerCall(*v.SetPricePerCall)
		}
		if v.SetImgInTokPerM != nil {
			cre = cre.SetSetImgInTokPerM(*v.SetImgInTokPerM)
		}
		if v.SetImgOutTokPerM != nil {
			cre = cre.SetSetImgOutTokPerM(*v.SetImgOutTokPerM)
		}
		if v.SetPricePerImage != nil {
			cre = cre.SetSetPricePerImage(*v.SetPricePerImage)
		}
		if _, err := cre.Save(ctx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteByModel 删除该模型全部变体（纯原语，无源守卫；调用方负责事务与
// manual 守卫 — 冒烟发现 2026-08-24：删条目不清变体致孤儿挂新条目）。
func (r *PriceVariantRepo) DeleteByModel(ctx context.Context, model string) error {
	_, err := r.client.PriceVariant.Delete().Where(pricevariant.ModelEQ(model)).Exec(ctx)
	return err
}

func toDomainVariant(v *ent.PriceVariant) *domain.PriceVariant {
	return &domain.PriceVariant{
		ID:                   v.ID,
		Model:                v.Model,
		Seq:                  v.Seq,
		ServiceTier:          v.ServiceTier,
		CtxMin:               v.CtxMin,
		CtxMax:               v.CtxMax,
		TimeStart:            v.TimeStart,
		TimeEnd:              v.TimeEnd,
		DowMask:              v.DowMask,
		MultBP:               v.MultBp,
		SetInputPerM:         v.SetInputPerM,
		SetOutputPerM:        v.SetOutputPerM,
		SetCacheReadPerM:     v.SetCacheReadPerM,
		SetCacheCreationPerM: v.SetCacheCreationPerM,
		SetPricePerCall:      v.SetPricePerCall,
		SetImgInTokPerM:      v.SetImgInTokPerM,
		SetImgOutTokPerM:     v.SetImgOutTokPerM,
		SetPricePerImage:     v.SetPricePerImage,
		CreatedAt:            v.CreatedAt,
		UpdatedAt:            v.UpdatedAt,
	}
}

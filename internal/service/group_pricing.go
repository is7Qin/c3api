// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// group_pricing.go：分组级价格覆盖的 service 写面/读面（spec group-price-override
// §4.5 r4 判定顺序、§7.3 方法、§9.1 契约）。
//
// 唯一权威在这里：判定顺序 = ① 组存在/软删（404）与 model 非空（400）→ ② rules==[]
// 短路删除（不读基底、不做 ③④⑤）→ ③ 通用规则校验 → ④ 基底相关校验 → ⑤ 上限
// （⑤b 每模型 ≤16 纯内存；⑤a 每组 ≤500 模型 / ≤2000 规则在写事务内、advisory 锁后
// 用 after 公式校验）。所有写路径统一走 s.store.WithTx：LockGroupPriceWrites →
// Get/Count → Replace/Delete（锁与写在同一个事务内，repo 不自开事务），提交后统一经
// reloadPricingAndNotifyCompiler 出口重新装载快照并发布 Pricing NOTIFY。
//
// 读面 Mode 投影（§7.3 r4 数据源）：单查 GET 用 DB store.GetPriceEntry 权威（冷路径
// 一次查询；写面 ④a 的归一与读面同一判据）；列表用单次定价快照 snap.entries 判定
// （零 N+1，允许 ≤reload 窗口的展示陈旧；写面仍以 DB 归一）。
//
// 覆盖写不触发 RequestCompile（成本面 ResolvedPricesByModel 不含覆盖；spec §5.3）。

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/storeerr"
)

// ListGroupPriceOverrides 该组全部覆盖（稀疏，无分页）：组不存在/已软删 → 404。
// Mode 用单次快照投影（§7.3 列表口径），不逐行查 DB。
func (s *Service) ListGroupPriceOverrides(ctx context.Context, groupID int64) ([]*domain.GroupPriceOverride, error) {
	if _, err := s.getGroupLive(ctx, groupID); err != nil {
		return nil, err
	}
	rows, err := s.store.ListGroupPriceOverrides(ctx, groupID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	// 零 N+1：一次快照读，按 (group, model) 的基底存在性投影 Mode（§4.4.8）。
	snap := s.priceSnapshot.Load()
	for _, ov := range rows {
		projectGroupOverrideMode(snap, ov)
	}
	return rows, nil
}

// GetGroupPriceOverride 单模型覆盖：组不存在/已软删 → 404；model 空 → 400；
// 无覆盖 → 空结构（200，由 handler 投影为 {Model, Mode:null, Rules:[]}）。
//
// Mode 投影权威是 DB price_entries（冷路径；§7.3 r4）：基底存在 ⇒ 一律 null（陈旧
// mode 被忽略，§4.4.8），下次 PUT 写库归一。
func (s *Service) GetGroupPriceOverride(ctx context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error) {
	if _, err := s.getGroupLive(ctx, groupID); err != nil {
		return nil, err
	}
	if model == "" {
		return nil, fmt.Errorf("%w: model is required", ErrInvalidInput)
	}
	ov, err := s.store.GetGroupPriceOverride(ctx, groupID, model)
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			// 无覆盖：空结构（Mode=nil 是唯一正确投影——没有可忽略的陈旧值）。
			return &domain.GroupPriceOverride{GroupID: groupID, Model: model}, nil
		}
		return nil, mapRepoErr(err)
	}
	baseExists, err := s.priceEntryExists(ctx, model)
	if err != nil {
		return nil, err
	}
	if baseExists {
		ov.Mode = nil
	}
	return ov, nil
}

// ReplaceGroupPriceOverride 整体替换单模型覆盖（判定顺序见文件头与 spec §4.5）：
// `rules: []` = 删除该覆盖（短路 200，不读基底、不做 ③④⑤）；非空 = ③④⑤ 校验后
// 事务内锁 + after 公式上限校验 + 替换。
func (s *Service) ReplaceGroupPriceOverride(ctx context.Context, groupID int64, model string, mode *domain.PriceMode, rules []*domain.PriceVariant) (*domain.GroupPriceOverride, error) {
	// ① 组存在/软删（404）与 model 非空（400）。
	if _, err := s.getGroupLive(ctx, groupID); err != nil {
		return nil, err
	}
	if model == "" {
		return nil, fmt.Errorf("%w: model is required", ErrInvalidInput)
	}

	// ② rules == [] → 短路删除：不读基底、不做 ③④⑤（base 缺失模型的删除必须
	// 200——否则「全局基底被删后残留补丁型覆盖」就永远无法从管理面清理）。
	if len(rules) == 0 {
		if err := s.store.WithTx(ctx, func(tx repository.TxStore) error {
			if err := tx.LockGroupPriceWrites(ctx, groupID); err != nil {
				return err
			}
			return tx.DeleteGroupPriceOverride(ctx, groupID, model)
		}); err != nil {
			return nil, mapRepoErr(err)
		}
		s.reloadPricingAndNotifyCompiler(ctx)
		return &domain.GroupPriceOverride{GroupID: groupID, Model: model}, nil
	}

	// ③ 通用规则校验（与基底无关：效果/mult 范围/seq≥1 且唯一）+ 规则排序副本。
	normalized, err := normalizeGroupPriceRules(model, rules)
	if err != nil {
		return nil, err
	}

	// ④ 基底相关校验：一次 store.GetPriceEntry（DB 权威；与 DeletePriceEntry 级联有
	// 良性竞态——后果是该组该模型 402，不是错价，spec §13 R3）。
	_, err = s.store.GetPriceEntry(ctx, model)
	switch {
	case err == nil:
		// ④a 基底存在且 mode 非空 → 写库前归一 mode=NULL（§4.4.8 降级；不报错）。
		mode = nil
	case errors.Is(err, storeerr.ErrNotFound):
		// ④b–④g 自立价（全局基底缺失）矩阵。
		if err := validateStandaloneGroupPriceOverride(model, mode, normalized); err != nil {
			return nil, err
		}
	default:
		return nil, err // store.GetPriceEntry 其它错误 → 透传 500
	}

	// ⑤b 每模型规则数上限（纯内存，先于事务）。
	if len(normalized) > domain.GroupPriceMaxRulesPerModel {
		return nil, fmt.Errorf("%w: at most %d rules per model (got %d)",
			ErrInvalidInput, domain.GroupPriceMaxRulesPerModel, len(normalized))
	}

	// ⑤a 上限（每组 ≤500 模型 / ≤2000 规则）：写事务内、advisory 锁后、替换前用
	// after 公式校验——锁让同组写串行，公式让「替换现有模型」不重复计入旧规则。
	var out *domain.GroupPriceOverride
	err = s.store.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.LockGroupPriceWrites(ctx, groupID); err != nil {
			return err
		}
		cur, err := tx.GetGroupPriceOverride(ctx, groupID, model)
		if err != nil && !errors.Is(err, storeerr.ErrNotFound) {
			return err
		}
		if err != nil {
			cur = nil // ErrNotFound ⇒ 现有规则数 0
		}
		models, rulesTotal, err := tx.CountGroupPriceOverrides(ctx, groupID)
		if err != nil {
			return err
		}
		curRules := int64(0)
		if cur != nil {
			curRules = int64(len(cur.Rules))
		}
		afterModels := models
		if cur == nil {
			afterModels++
		}
		afterRules := rulesTotal - curRules + int64(len(normalized))
		if afterModels > int64(domain.GroupPriceMaxModelsPerGroup) {
			return fmt.Errorf("%w: group %d override model limit exceeded: %d > %d",
				ErrInvalidInput, groupID, afterModels, domain.GroupPriceMaxModelsPerGroup)
		}
		if afterRules > int64(domain.GroupPriceMaxRulesPerGroup) {
			return fmt.Errorf("%w: group %d override rule limit exceeded: %d > %d",
				ErrInvalidInput, groupID, afterRules, domain.GroupPriceMaxRulesPerGroup)
		}
		// mode 已归一（基底存在 = nil）；Replace 不自开事务，与锁/计数同事务。
		replaced, err := tx.ReplaceGroupPriceOverride(ctx, groupID, model, mode, normalized)
		if err != nil {
			return err
		}
		out = replaced
		return nil
	})
	if err != nil {
		return nil, mapRepoErr(err)
	}
	s.reloadPricingAndNotifyCompiler(ctx)
	return out, nil
}

// DeleteGroupPriceOverride 清除单模型覆盖（幂等：不存在也成功；组不存在/软删 → 404）。
// 与 rules:[] 删除同路径（事务内 Lock → Delete），消除「删除 vs 替换」并发下的
// 复活/500（spec §4.5 最终落点）。
func (s *Service) DeleteGroupPriceOverride(ctx context.Context, groupID int64, model string) error {
	if _, err := s.getGroupLive(ctx, groupID); err != nil {
		return err
	}
	if model == "" {
		return fmt.Errorf("%w: model is required", ErrInvalidInput)
	}
	if err := s.store.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.LockGroupPriceWrites(ctx, groupID); err != nil {
			return err
		}
		return tx.DeleteGroupPriceOverride(ctx, groupID, model)
	}); err != nil {
		return mapRepoErr(err)
	}
	s.reloadPricingAndNotifyCompiler(ctx)
	return nil
}

// priceEntryExists 基底存在性判定（GetPriceEntry 的 ErrNotFound = 不存在；其它错误
// 透传——写面/读面都不得把「读不出来」当成「无基底」静默降级）。
func (s *Service) priceEntryExists(ctx context.Context, model string) (bool, error) {
	_, err := s.store.GetPriceEntry(ctx, model)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	return false, err
}

// projectGroupOverrideMode 读面 Mode 投影（§4.4.8）：全局基底存在 ⇒ Mode=nil。
// snap 为 nil（未装载）时不投影（保留 DB 值——冷启动窗口不臆造）。
func projectGroupOverrideMode(snap *priceSnapshot, ov *domain.GroupPriceOverride) {
	if snap == nil || ov == nil {
		return
	}
	if _, ok := snap.entries[ov.Model]; ok {
		ov.Mode = nil
	}
}

// normalizeGroupPriceRules ③ 通用规则校验并返回按 Seq 升序的规则副本（副本绝不复用
// 调用方指针：写库后 service 返回的规则与快照共享只读内存，调用方不得再改）。
//
// 口径与 ReplacePriceVariants 一致（效果至少其一、mult_bp ∈ [0,100000]），额外
// 增加组规则新增的 ③b：seq ≥ 1 且唯一（有序语义；不依赖 repo 唯一约束→500——
// 现状 variants 的 dup seq 就是 repo 普通 error，组规则不得照抄）。
func normalizeGroupPriceRules(model string, rules []*domain.PriceVariant) ([]*domain.PriceVariant, error) {
	out := make([]*domain.PriceVariant, 0, len(rules))
	seen := make(map[int]struct{}, len(rules))
	for i, r := range rules {
		if r == nil {
			return nil, fmt.Errorf("%w: rule %d is null", ErrInvalidInput, i)
		}
		hasEffect := r.MultBP != nil || r.SetInputPerM != nil || r.SetOutputPerM != nil ||
			r.SetCacheReadPerM != nil || r.SetCacheCreationPerM != nil || r.SetPricePerCall != nil ||
			r.SetImgInTokPerM != nil || r.SetImgOutTokPerM != nil || r.SetPricePerImage != nil
		if !hasEffect {
			return nil, fmt.Errorf("%w: rule seq %d requires at least one effect", ErrInvalidInput, r.Seq)
		}
		if r.MultBP != nil && (*r.MultBP < 0 || *r.MultBP > 100000) {
			return nil, fmt.Errorf("%w: rule seq %d multiplier must be in [0,10]", ErrInvalidInput, r.Seq)
		}
		if r.Seq < 1 {
			return nil, fmt.Errorf("%w: rule seq must be >= 1 (got %d)", ErrInvalidInput, r.Seq)
		}
		if _, dup := seen[r.Seq]; dup {
			return nil, fmt.Errorf("%w: duplicate rule seq %d", ErrInvalidInput, r.Seq)
		}
		seen[r.Seq] = struct{}{}
		rc := *r
		rc.Model = model // domain 不变量：规则 Model 恒 = 覆盖 Model
		out = append(out, &rc)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

// validateStandaloneGroupPriceOverride ④b–④g：全局基底缺失时的自立价矩阵。
// 只有 mode 非空才可能计价（规则层不能脱离基底存在），且必须恰好一条完整的
// 无条件规则扮演合成基底（排最后，条件规则叠加在它之上）；无条件规则不得带
// mult_bp（对空基底乘倍率静默无效 → 必须拒绝）。
func validateStandaloneGroupPriceOverride(model string, mode *domain.PriceMode, rules []*domain.PriceVariant) error {
	// ④b 基底不存在且 mode 空/非法 → 400。
	if mode == nil || !mode.Valid() {
		return fmt.Errorf("%w: model %q has no global price entry: mode (token/call/image) is required",
			ErrInvalidInput, model)
	}
	// ④c 恰好一条无条件规则；④g「条件规则的全部条件为空」= 第二条无条件规则，
	// 因此 uncond != 1 同时覆盖两者。
	uncond := 0
	var baseRule *domain.PriceVariant
	for _, r := range rules {
		if groupRuleIsUnconditional(r) {
			uncond++
			baseRule = r
		}
	}
	if uncond != 1 {
		return fmt.Errorf("%w: standalone override for model %q requires exactly one unconditional rule (got %d)",
			ErrInvalidInput, model, uncond)
	}
	// ④d 无条件规则必须是 seq 最大（排最后；规则按 seq 升序，最后一条即最大）。
	if last := rules[len(rules)-1]; baseRule.Seq != last.Seq {
		return fmt.Errorf("%w: standalone override for model %q requires the unconditional rule to have the highest seq (last)",
			ErrInvalidInput, model)
	}
	// ④f 无条件规则带 mult_bp → 400（乘空基底静默无效）。
	if baseRule.MultBP != nil {
		return fmt.Errorf("%w: standalone override for model %q must not set multiplier on the unconditional rule",
			ErrInvalidInput, model)
	}
	// ④e 完整无条件规则：token = input+output；call = price_per_call；image = 任一图像分量。
	switch *mode {
	case domain.PriceModeToken:
		if baseRule.SetInputPerM == nil || baseRule.SetOutputPerM == nil {
			return fmt.Errorf("%w: standalone token override for model %q requires input and output prices",
				ErrInvalidInput, model)
		}
	case domain.PriceModeCall:
		if baseRule.SetPricePerCall == nil {
			return fmt.Errorf("%w: standalone call override for model %q requires price_per_call",
				ErrInvalidInput, model)
		}
	case domain.PriceModeImage:
		if baseRule.SetImgInTokPerM == nil && baseRule.SetImgOutTokPerM == nil && baseRule.SetPricePerImage == nil {
			return fmt.Errorf("%w: standalone image override for model %q requires at least one image price component",
				ErrInvalidInput, model)
		}
	}
	// ④h 条件规则稀疏（只配部分字段）允许——无需校验。
	return nil
}

// groupRuleIsUnconditional 条件全空 = 通配（与 domain.ruleIsUnconditional 同义；
// 判据是「全 nil」而不是「零值」，绝不能把显式 0 条件当成未配置）。
func groupRuleIsUnconditional(r *domain.PriceVariant) bool {
	return r.ServiceTier == nil && r.CtxMin == nil && r.CtxMax == nil &&
		r.TimeStart == nil && r.TimeEnd == nil && r.DowMask == nil
}

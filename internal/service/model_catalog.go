// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// 用户面「模型 / 定价」目录只读投影（/api/user/models）：复用调度器模型快照 +
// 价格快照 + 分组归属读，零新增常驻结构。每个组按「全局基底 + 全局变体 + 本组
// 覆盖层」合成展示价（不乘组/用户倍率——倍率由前端展示、计费时施加）。

// PriceDisplay 模型展示价格：entry 基底（nil = 无价模型，Mode 不可知）+ 全部
// 条件变体（按 Seq 升序，装载时已排序）。**无 at / 无时区归一**——展示「基底价
// + 全部条件变体」，不解析生效变体；唯一例外是组覆盖的**无条件规则**（恒命中），
// 它由解析核投影进 Entry（§5.4：展示合成必须委托解析核，禁止第二套 mult/set）。
type PriceDisplay struct {
	Entry    *domain.PriceEntry
	Variants []*domain.PriceVariant
}

// PriceDisplayGroup 一组待投影的模型（调用方逐组收集 RouteModels 结果后一次投影）。
type PriceDisplayGroup struct {
	GroupID int64
	Models  []string
}

// RouteModels 组可路由模型（去重排序，与 GET /v1/models 同源）：经既有 Scheduler
// 注入面能力探测（s.sched.(RouteModelsProvider)）——未装配/不支持 → (nil,false)
// 降级；否则委托 GroupModels。false = 快照未加载/组失效——调用方按该组空模型
// 集合处理（不区分两者）。
func (s *Service) RouteModels(groupID int64) ([]string, bool) {
	rm, ok := s.sched.(RouteModelsProvider)
	if !ok {
		return nil, false
	}
	return rm.GroupModels(groupID)
}

// GroupMultiplierOverrides 该用户在各组的**专属**倍率覆盖（万分数，仅
// group_assignments.price_multiplier 非 nil 的项）：用户面模型目录/分组列表据此
// 求有效倍率 = 覆盖 ?? 组默认 Group.PriceMultiplier。经既有 Store 面读取——无新增
// 装配参数、无新增常驻结构（与调度器模型面同属「复用既有依赖」）。
func (s *Service) GroupMultiplierOverrides(ctx context.Context, userID int64) (map[int64]int, error) {
	as, err := s.store.ListAssignmentsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int, len(as))
	for _, a := range as {
		if a.PriceMultiplier != nil {
			out[a.GroupID] = *a.PriceMultiplier
		}
	}
	return out, nil
}

// OrgMultiplierOverrides 该用户经其 **active 组织**在各组的专属倍率（万分数；
// 仅非 NULL 授予）。展示面的 org 候选：与 billing 的政策域快照同一条判据
// （active 成员 + active 组织 + 非 NULL 倍率），只是这里实时查、不做快照。
//
// 有效倍率的三层定序只有一份实现（domain.EffectiveMultiplier）：
// 用户覆盖 > 组织授予 > 组默认。
func (s *Service) OrgMultiplierOverrides(ctx context.Context, userID int64) (map[int64]int, error) {
	return s.store.ListOrgMultipliersForUser(ctx, userID)
}

// PriceDisplaysByGroup 组感知展示投影（spec §10.1/§5.4）：组 → 模型 → 展示数据。
// **单次价格快照读 + 循环外一次 now**（展示只用无条件规则，与 tz/tier 无关）。
//
// 每组：
//   - 全局基底存在：Entry = base（有覆盖时按「无条件规则层」经解析核投影 8 个价
//     字段的副本；Mode/Provider/元数据逐位保留 base），Variants = 本组条件规则
//     ++ 全局变体；
//   - 全局基底缺失且覆盖带 mode：Entry = 解析核合成的自立价（Mode=覆盖 mode），
//     Variants = 本组条件规则；
//   - 其余：Entry=nil，Variants = 本组条件规则 ++ 全局变体（孤儿变体仍收录）；
//     entry+variants 都空 → 跳过（与旧实现跳过条件一致）。
//
// 快照未加载 → nil。无覆盖时 Entry/Variants 与旧 PriceDisplayForModels 逐位等价
// （快照指针、零复制）。
func (s *Service) PriceDisplaysByGroup(groups []PriceDisplayGroup) map[int64]map[string]PriceDisplay {
	snap := s.priceSnapshot.Load()
	if snap == nil {
		return nil
	}
	now := time.Now() // 循环外一次：条件规则不参与展示投影（只用无条件规则）
	out := make(map[int64]map[string]PriceDisplay, len(groups))
	for _, g := range groups {
		byModel := make(map[string]PriceDisplay, len(g.Models))
		// nil map 读：无覆盖组零成本（Go 对 nil map 的读合法，不需要额外 guard）。
		overrides := snap.overrides[g.GroupID]
		for _, model := range g.Models {
			if _, dup := byModel[model]; dup {
				continue // 同组重复模型只算一次
			}
			base := snap.entries[model]
			stored := snap.variants[model]
			var ov *domain.GroupPriceOverride
			if slot := overrides[model]; slot != nil {
				ov = slot.ov
			}
			var u *domain.PriceVariant
			if ov != nil {
				u = ov.UnconditionalRule()
			}
			switch {
			case base != nil:
				entry := base
				if u != nil {
					// 无条件规则恒命中：委托解析核（variants=nil + 单条无条件规则），
					// 不重写第二套 mult/set 算术。mode 忽略（有基底时 Mode 不进内核），
					// 与计费/读面同一不变量（§4.4.8）。
					rp, _ := domain.ResolveEntryPricesForGroup(base, nil,
						&domain.GroupPriceOverride{Rules: []*domain.PriceVariant{u}}, "", 0, now)
					entry = projectPriceEntry(base, rp)
				}
				variants := stored
				if ov != nil {
					variants = append(slices.Clone(ov.ConditionalRules()), stored...)
				}
				byModel[model] = PriceDisplay{Entry: entry, Variants: variants}
			case ov != nil && ov.Mode != nil && u != nil:
				// 自立价（全局基底缺失）：只用无条件规则合成基底（Rules 仅 [u]，
				// 内核不接收条件规则），展示 Entry 取合成结果；条件规则以 Variants
				// 原样透出（不并入 Entry）。
				rp, ok := domain.ResolveEntryPricesForGroup(nil, nil,
					&domain.GroupPriceOverride{Mode: ov.Mode, Rules: []*domain.PriceVariant{u}}, "", 0, now)
				if !ok {
					continue // DB 手改防御：合成基底不可定价 → 按无价处理
				}
				byModel[model] = PriceDisplay{Entry: projectSynthetic(*ov.Mode, model, rp), Variants: ov.ConditionalRules()}
			default:
				// 维持旧形状：孤儿全局变体仍透出；陈旧补丁行的条件规则追加在前。
				variants := stored
				if ov != nil {
					variants = append(slices.Clone(ov.ConditionalRules()), stored...)
				}
				if len(variants) == 0 {
					continue
				}
				byModel[model] = PriceDisplay{Entry: nil, Variants: variants}
			}
		}
		out[g.GroupID] = byModel
	}
	return out
}

// projectPriceEntry 由解析核结果投影展示 Entry：复制 base 全部元数据（ID/Model/
// Mode/Provider/上限/来源/时间戳…），只替换价格字段。**纯赋值，无算术**——算术
// 唯一在 domain 解析核（mult 取整/set 覆盖），展示面不得复制（spec §5.4）。
func projectPriceEntry(base *domain.PriceEntry, rp domain.ResolvedPrices) *domain.PriceEntry {
	e := *base
	e.InputPerM = rp.InputPerM
	e.OutputPerM = rp.OutputPerM
	e.CacheReadPerM = rp.CacheReadPerM
	e.CacheWritePerM = rp.CacheWritePerM
	// 1h 缓存写价：解析核恒取基底（不被组规则 mult/set 触碰，N4），投影照抄即可。
	e.CacheWrite1hPerM = rp.CacheWrite1hPerM
	e.PricePerCall = rp.PricePerCall
	e.ImgInTokPerM = rp.ImgInTokPerM
	e.ImgOutTokPerM = rp.ImgOutTokPerM
	e.PricePerImage = rp.PricePerImage
	return &e
}

// projectSynthetic 自立价合成展示 Entry：全局基底缺失时，展示价就是覆盖的无条件
// 规则（= 合成基底）字段。Mode 取覆盖 mode；ID/来源/时间戳/Provider 均为零值
// （合成基底不对应任何价格行，用户面契约不消费这些字段）。仅字段赋值。
func projectSynthetic(mode domain.PriceMode, model string, rp domain.ResolvedPrices) *domain.PriceEntry {
	return &domain.PriceEntry{
		Model:            model,
		Mode:             mode,
		InputPerM:        rp.InputPerM,
		OutputPerM:       rp.OutputPerM,
		CacheReadPerM:    rp.CacheReadPerM,
		CacheWritePerM:   rp.CacheWritePerM,
		CacheWrite1hPerM: rp.CacheWrite1hPerM,
		PricePerCall:     rp.PricePerCall,
		ImgInTokPerM:     rp.ImgInTokPerM,
		ImgOutTokPerM:    rp.ImgOutTokPerM,
		PricePerImage:    rp.PricePerImage,
	}
}

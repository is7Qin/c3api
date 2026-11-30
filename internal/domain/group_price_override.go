// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 分组级价格覆盖（group price override）：某个分组对某个模型的**稀疏、可条件化**
// 价格补丁层。取值链：
//
//	全局 price_entries 基底 → 全局 price_variants（首中即停）→ 本覆盖的规则层
//	（首中即停）→ 组/用户倍率（后置，不在本类型内）
//
// 规则复用 PriceVariant（条件与效果 mult_bp/set_* 逐字段同构）——不造第二套效果
// 语言：解析核、展示合成、写面校验都只有一份 mult/set 实现。
//
// 不可变契约：装载进定价快照后只读共享（快照内指针，与 PriceEntry/PriceVariant
// 同级）；Rules 按 Seq 升序（装载层排序）。除测试外不得就地修改。
type GroupPriceOverride struct {
	GroupID int64
	Model   string
	// Mode 只在「全局 price_entries 无该模型」时用于合成自立价基底（写法面保证
	// 无条件规则完整）；全局基底存在时**一律忽略**（陈旧行 tolerated：解析/读面/
	// 展示同一不变量，下次 PUT 时归一为 NULL）。
	Mode *PriceMode
	// Rules 按 Seq 升序的有序规则层；Model 字段恒等于本覆盖的 Model。
	Rules []*PriceVariant
}

// 规则量上限（规格 §4.7）。硬校验在 service 写事务内（锁后、替换后计数）；domain
// 只承载常量——它是层间共享的唯一数值来源，不在 service 复制字面量。
const (
	// GroupPriceMaxRulesPerModel 单个 (组, 模型) 覆盖的规则数上限。
	GroupPriceMaxRulesPerModel = 16
	// GroupPriceMaxModelsPerGroup 单个组可配置覆盖的模型数上限。
	GroupPriceMaxModelsPerGroup = 500
	// GroupPriceMaxRulesPerGroup 单个组的规则总数上限（含全部模型）。
	GroupPriceMaxRulesPerGroup = 2000
)

// UnconditionalRule 返回首条「条件全空」的规则（通配；排在规则层前面会遮蔽后续
// 条件规则）；无则 nil。解析核仅在「全局基底缺失」的自立价分支用它合成基底。
//
// nil receiver 安全（快照里无覆盖时通常就是 nil）。
func (o *GroupPriceOverride) UnconditionalRule() *PriceVariant {
	if o == nil {
		return nil
	}
	for _, r := range o.Rules {
		if r != nil && IsUnconditionalRule(r) {
			return r
		}
	}
	return nil
}

// ConditionalRules 返回排除无条件规则后的条件规则只读视图（保持原 Seq 序）。
//
// 返回切片**不与 o.Rules 共享底层数组**（`make` 新切片）——本方法服务**展示面**
// 等冷路径；解析核的自立价分支为保「0 额外分配」门，改用**指针排除**无条件规则
// （见 price_resolve.go 的 ResolveEntryPricesForGroup），不调用本方法。
func (o *GroupPriceOverride) ConditionalRules() []*PriceVariant {
	if o == nil || len(o.Rules) == 0 {
		return nil
	}
	out := make([]*PriceVariant, 0, len(o.Rules))
	for _, r := range o.Rules {
		if r == nil || IsUnconditionalRule(r) {
			continue
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// IsUnconditionalRule 条件全空 = 通配（无条件规则）。判据与 variantMatches 的
// 「全 nil 直接命中」同义：一处改条件字段时两边一起动。
//
// 导出供 service 写面复用（spec §4.5 ④c/④d/④g 的「恰好一条无条件规则 / 排最后 /
// 条件规则稀疏」判定）——**写面/分类判据唯一实现**；匹配面 variantMatches 的
// 快捷命中仍需同步条件字段（它做的是逐条件比较，不能调用分类谓词完成匹配）。
// nil 安全（快照/测试夹具里可能出现 nil 规则位）。
func IsUnconditionalRule(r *PriceVariant) bool {
	if r == nil {
		return false
	}
	return r.ServiceTier == nil && r.CtxMin == nil && r.CtxMax == nil &&
		r.TimeStart == nil && r.TimeEnd == nil && r.DowMask == nil
}

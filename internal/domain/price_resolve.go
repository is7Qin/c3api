// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"fmt"
	"strconv"
	"time"
)

// 价格解析核：entry → ResolvedPrices 基底 + 首中即停变体应用。纯函数、
// 零外部依赖——service 快照读与测试假实现共用同一实现（防逻辑漂移）。

// ResolveEntryPrices 统一价格解析：基底取 entry 分量，按 seq 升序找第一条
// 匹配（tier/上下文/时段/星期 AND 组合）的变体应用 mult_bp/set_* 后返回。
// variants 无需预排序——调用方按 seq 升序传入；首中即停。
func ResolveEntryPrices(entry *PriceEntry, variants []*PriceVariant, tier string, promptTokens int64, at time.Time) (ResolvedPrices, bool) {
	return resolveEntryPrices(entry, variants, tier, promptTokens, at, nil)
}

func resolveEntryPrices(entry *PriceEntry, variants []*PriceVariant, tier string, promptTokens int64, at time.Time, probe *priceProbe) (ResolvedPrices, bool) {
	if entry == nil {
		return ResolvedPrices{}, false
	}
	rp := ResolvedPrices{
		Mode:           entry.Mode,
		InputPerM:      entry.InputPerM,
		OutputPerM:     entry.OutputPerM,
		CacheReadPerM:  entry.CacheReadPerM,
		CacheWritePerM: entry.CacheWritePerM,
		// 1h 缓存写价**只**取基底：变体的 mult/set 效果表（8 分量）不触碰它（N4），
		// 语义判别由 TestResolvePricesCacheWrite1h 的 tier/above/fast 用例钉住。
		CacheWrite1hPerM: entry.CacheWrite1hPerM,
		PricePerCall:     entry.PricePerCall,
		ImgInTokPerM:     entry.ImgInTokPerM,
		ImgOutTokPerM:    entry.ImgOutTokPerM,
		PricePerImage:    entry.PricePerImage,
		Provider:         entry.Provider,
	}
	if v := firstMatch(variants, nil, tier, promptTokens, at, probe); v != nil {
		if probe == nil {
			rp.VariantSeq = new(v.Seq)
		}
		return applyEffect(rp, v, probe)
	}
	return rp, true
}

// PriceStatus 预检只需可计价性，不把临时单价指针交给请求或用量行。
type PriceStatus uint8

const (
	PriceMissing PriceStatus = iota
	PriceAvailable
	PriceOverflow
)

// HasImagePrice 显式零是有效图片价，三个分量全空才是缺价。
func (rp ResolvedPrices) HasImagePrice() bool {
	return rp.ImgInTokPerM != nil || rp.ImgOutTokPerM != nil || rp.PricePerImage != nil
}

func (rp ResolvedPrices) PriceStatus(format RequestFormat, found bool) PriceStatus {
	if rp.Overflow {
		return PriceOverflow
	}
	if !found || (format == FormatOpenAIImages && !rp.HasImagePrice()) {
		return PriceMissing
	}
	return PriceAvailable
}

// priceProbe 只在预检时传入。两层规则按分量复用同一组栈槽；next 是首中可能改变的下一个长度。
type priceProbe struct {
	values [8]int64
	next   int64
}

// PrecheckEntryPricesForGroup 与结算共用解析核。search 的长度确定为 0；其余格式长度未知，
// 只要存在一种可计价长度就留给实际用量决议。首中结果仅在 ctx_min / ctx_max 边界变化，
// 因此从首段开始，只有当前段不可计价时才需要继续探测，不能用 0 代表所有长度。
// 每个可达的首中切换点至多重扫一次；若 n 条规则依次首中且均不可计价，最坏 O(n²)。
func PrecheckEntryPricesForGroup(entry *PriceEntry, variants []*PriceVariant, override *GroupPriceOverride,
	tier string, at time.Time, format RequestFormat) PriceStatus {
	var probe priceProbe
	status := PriceMissing
	for tokens := int64(0); ; tokens = probe.next {
		probe.next = 0
		rp, ok := resolveEntryPricesForGroup(entry, variants, override, tier, tokens, at, &probe)
		switch rp.PriceStatus(format, ok) {
		case PriceAvailable:
			return PriceAvailable
		case PriceOverflow:
			status = PriceOverflow
		}
		if format == FormatOpenAISearch || probe.next == 0 {
			return status
		}
	}
}

// variantMatches 变体条件匹配：全 nil = 通配；非 nil 条件全过才命中。
func variantMatches(v *PriceVariant, tier string, promptTokens int64, at time.Time) bool {
	if v.ServiceTier != nil && *v.ServiceTier != tier {
		return false
	}
	if v.CtxMin != nil && promptTokens < *v.CtxMin {
		return false
	}
	if v.CtxMax != nil && promptTokens >= *v.CtxMax {
		return false
	}
	if v.TimeStart != nil || v.TimeEnd != nil {
		if !timeMatches(v.TimeStart, v.TimeEnd, at) {
			return false
		}
	}
	if v.DowMask != nil {
		wd := int(at.Weekday()) // 0=Sun
		if (*v.DowMask>>wd)&1 == 0 {
			return false
		}
	}
	return true
}

func timeMatches(start, end *string, at time.Time) bool {
	if start == nil && end == nil {
		return true
	}
	// 规范 HH:MM 热路径零分配；非规范旧值保持原有扫描语义。
	parse := func(s string) int {
		if len(s) == 5 && s[2] == ':' {
			h, eh := strconv.Atoi(s[:2])
			m, em := strconv.Atoi(s[3:])
			if eh == nil && em == nil {
				return h*60 + m
			}
		}
		var h, m int
		fmt.Sscanf(s, "%d:%d", &h, &m)
		return h*60 + m
	}
	cur := at.Hour()*60 + at.Minute()
	if start != nil && end != nil {
		s := parse(*start)
		e := parse(*end)
		if s == e {
			return true
		}
		if s < e {
			return cur >= s && cur < e
		}
		// midnight wrap
		return cur >= s || cur < e
	}
	if start != nil {
		s := parse(*start)
		return cur >= s
	}
	if end != nil {
		e := parse(*end)
		return cur < e
	}
	return true
}

// ---- 分组级价格覆盖扩展（group price override；spec §4.3 r4.5）----
//
// S0 严格短路：组覆盖只在售价面入口 ResolveEntryPricesForGroup 执行，
// override == nil 时第一次判断就短路回成本面内核。

// ResolveEntryPricesForGroup 组覆盖解析：在全局基底 + 全局变体（BASE 内核）之后
// 叠加该组的规则层（字段级 set_* + mult_bp，首中即停），或在全局基底缺失时用
// 组无条件规则合成自立价基底、再叠加条件规则。
//
//   - override == nil：**直接短路**回 ResolveEntryPrices（未启用路径零语义分叉、
//     零分配，与成本面同一实现）。
//   - 有全局基底：组规则层叠加在全局变体结果之上；`override.Mode` 一律忽略
//     （陈旧行 tolerated，§4.4.5）；`VariantSeq` 保留全局变体 seq（组规则命中不写）。
//   - 无全局基底：只有 `override.Mode != nil` 才能自立价；无条件规则合成基底后，
//     条件规则首中叠加（指针排除无条件规则，零分配）。
func ResolveEntryPricesForGroup(entry *PriceEntry, variants []*PriceVariant,
	override *GroupPriceOverride, tier string, promptTokens int64, at time.Time) (ResolvedPrices, bool) {
	return resolveEntryPricesForGroup(entry, variants, override, tier, promptTokens, at, nil)
}

func resolveEntryPricesForGroup(entry *PriceEntry, variants []*PriceVariant,
	override *GroupPriceOverride, tier string, promptTokens int64, at time.Time, probe *priceProbe) (ResolvedPrices, bool) {
	if override == nil {
		return resolveEntryPrices(entry, variants, tier, promptTokens, at, probe)
	}

	if entry != nil {
		rp, ok := resolveEntryPrices(entry, variants, tier, promptTokens, at, probe)
		if !ok {
			return rp, false // 算术失败不能降级为无基底自立价。
		}
		// 有 base 时无条件规则就是普通规则层（照常参与首中），不再特殊降解。
		if r := firstMatch(override.Rules, nil, tier, promptTokens, at, probe); r != nil {
			return applyEffect(rp, r, probe)
		}
		return rp, true
	}

	// 全局基底缺失：只有「自立价」覆盖（mode 非空）才能计价；否则维持现状 402 语义。
	if override.Mode == nil {
		return ResolvedPrices{}, false
	}
	u := override.UnconditionalRule()
	if u == nil {
		return ResolvedPrices{}, false // DB 手改防御：先于任何解引用
	}
	rp, ok := applyEffect(ResolvedPrices{Mode: *override.Mode}, u, probe)
	if !ok {
		return rp, false
	}
	if !syntheticBasePriced(&rp) {
		return ResolvedPrices{}, false // DB 手改防御：合成基底不可定价 ⇒ 402 而不是错价
	}
	// 条件规则叠加：逐条指针排除 u（**不调用 ConditionalRules()**——那会 make 新切片，
	// 破坏「自立价 0 额外分配」门；其返回值只服务展示面）。
	//
	// 退化数据（DB 手改）语义：合法写面保证「无条件规则唯一且排在最后」（§4.5 ④c/④g），
	// 此处只排除**首个**无条件规则 u（它已充作合成基底）；若非法数据带多条无条件规则，
	// 其余无条件规则会作为「条件层首中」被叠加（variantMatches 恒真）——防御性未定义行为，
	// 不产生 panic/错价以外的副作用。多无条件规则由 P3 写面 ④g 校验拒绝。
	if r := firstMatch(override.Rules, u, tier, promptTokens, at, probe); r != nil {
		return applyEffect(rp, r, probe)
	}
	return rp, true
}

// firstMatch 返回按 seq 升序第一条条件全过的规则。自立价跳过已用作基底的 skip。
// 预检只记录到首中为止的边界：后续规则被遮挡，不可能先改变结论。
func firstMatch(list []*PriceVariant, skip *PriceVariant, tier string, promptTokens int64, at time.Time, probe *priceProbe) *PriceVariant {
	for _, v := range list {
		if v == nil || v == skip {
			continue
		}
		// 当前命中只能在上界退出。尚未到下界的规则，在下界用同一个判据
		// 试匹配：档位/时段/星期不符或空区间都不会改变首中。
		candidate, bound := promptTokens, v.CtxMax
		if probe != nil && v.CtxMin != nil && *v.CtxMin > promptTokens {
			if probe.next != 0 && *v.CtxMin >= probe.next {
				continue // 已有更近的分界，届时重新决议。
			}
			candidate, bound = *v.CtxMin, v.CtxMin
		}
		if !variantMatches(v, tier, candidate, at) {
			continue
		}
		if probe != nil && bound != nil && (probe.next == 0 || *bound < probe.next) {
			probe.next = *bound
		}
		if candidate == promptTokens {
			return v
		}
	}
	return nil
}

// applyEffect 全局变体与组规则共用：同层显式 set_* 绝对覆盖，跳过无效的乘算。
// 结算时写独立的快照指针；预检只借用 set 值或按分量在栈上保存乘积。1h 价始终不动。
func applyEffect(rp ResolvedPrices, v *PriceVariant, probe *priceProbe) (ResolvedPrices, bool) {
	apply := func(slot int, base, set *int64) *int64 {
		if set != nil {
			if probe != nil {
				return set
			}
			return new(*set)
		}
		if base == nil || v.MultBP == nil || rp.Overflow {
			return base
		}
		value, ok := MultiplyBP(*base, min(max(*v.MultBP, 0), 100000))
		if !ok {
			rp.Overflow = true
			return nil
		}
		if probe != nil {
			probe.values[slot] = value
			return &probe.values[slot]
		}
		return new(value)
	}
	rp.InputPerM = apply(0, rp.InputPerM, v.SetInputPerM)
	rp.OutputPerM = apply(1, rp.OutputPerM, v.SetOutputPerM)
	rp.CacheReadPerM = apply(2, rp.CacheReadPerM, v.SetCacheReadPerM)
	rp.CacheWritePerM = apply(3, rp.CacheWritePerM, v.SetCacheCreationPerM)
	rp.PricePerCall = apply(4, rp.PricePerCall, v.SetPricePerCall)
	rp.ImgInTokPerM = apply(5, rp.ImgInTokPerM, v.SetImgInTokPerM)
	rp.ImgOutTokPerM = apply(6, rp.ImgOutTokPerM, v.SetImgOutTokPerM)
	rp.PricePerImage = apply(7, rp.PricePerImage, v.SetPricePerImage)
	if rp.Overflow {
		return ResolvedPrices{Overflow: true}, false
	}
	return rp, true
}

// syntheticBasePriced 判定「自立价合成基底」是否可定价（与写面 ④e 同一分量口径）：
//
//	token: input+output 齐；call: price_per_call；image: 任一图像分量。
//
// 合法写面到不了缺失（P3 校验 400），这里只为 DB 手改兜底。
func syntheticBasePriced(rp *ResolvedPrices) bool {
	switch rp.Mode {
	case PriceModeToken:
		return rp.InputPerM != nil && rp.OutputPerM != nil
	case PriceModeCall:
		return rp.PricePerCall != nil
	case PriceModeImage:
		return rp.HasImagePrice()
	default:
		return false
	}
}
